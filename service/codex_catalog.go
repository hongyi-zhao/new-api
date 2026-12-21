package service

import (
	"context"
	"crypto/sha256"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/QuantumNous/new-api/setting/reasoning"
)

// A channel is one OAuth account. No credentials, inferred subscriptions or
// entitlement changes are written to the DB. A transient outage may only
// reuse this exact credential's last successful observation for a short time.
type codexSnapshot struct {
	scope   [32]byte
	keyHash [32]byte
	expires time.Time
	names   map[string]codexGrant
}

type codexGrant struct {
	target string
	listed bool
}

type codexCatalog struct {
	mu   sync.RWMutex
	byID map[int]codexSnapshot
	wake chan struct{}
}

var liveCodex = codexCatalog{byID: make(map[int]codexSnapshot), wake: make(chan struct{}, 1)}

func codexScope(ch *model.Channel) [32]byte {
	return sha256.Sum256([]byte(ch.GetBaseURL() + "\x00" + ch.Key + "\x00" + ch.Models + "\x00" + ch.GetModelMapping()))
}

// Follow the relay's chained mappings, including aliases with @ modifiers.
// A cycle, malformed mapping or undeclared name must never expand access.
func codexAllowedNames(ch *model.Channel, items []codexModel) map[string]codexGrant {
	mapped := map[string]string{}
	if raw := ch.GetModelMapping(); raw != "" && common.Unmarshal([]byte(raw), &mapped) != nil {
		return nil
	}
	upstream := map[string]bool{}
	for _, item := range items {
		upstream[item.Slug] = item.Visibility == "" || item.Visibility == "list"
	}
	names := map[string]codexGrant{}
	for _, raw := range ch.GetModels() {
		name := strings.TrimSpace(raw)
		target := name
		for range len(mapped) + 1 {
			base := reasoning.BaseModelName(target)
			next := mapped[target]
			if next == "" {
				next = mapped[base]
			}
			if next == "" || next == target {
				if listed, ok := upstream[base]; ok {
					names[name] = codexGrant{base, listed}
				}
				break
			}
			target = next
		}
	}
	return names
}

func (catalog *codexCatalog) allows(ch *model.Channel, name string) bool {
	if ch.ChannelInfo.IsMultiKey || ch.Status != common.ChannelStatusEnabled {
		return false
	}
	catalog.mu.RLock()
	entry, ok := catalog.byID[ch.Id]
	catalog.mu.RUnlock()
	if !ok || entry.scope != codexScope(ch) {
		select {
		case catalog.wake <- struct{}{}:
		default:
		}
		return false
	}
	if !time.Now().Before(entry.expires) {
		return false
	}
	if _, ok := entry.names[name]; ok {
		return true
	}
	_, ok = entry.names[ratio_setting.RoutingMatchModelName(name)]
	return ok
}

func (catalog *codexCatalog) record(ch *model.Channel, items []codexModel, status int, err error, now time.Time) {
	next := codexSnapshot{scope: codexScope(ch), keyHash: sha256.Sum256([]byte(ch.Key))}
	success := status == http.StatusOK && err == nil
	if success {
		next.expires = now.Add(5 * time.Minute)
		next.names = codexAllowedNames(ch, items)
	}
	catalog.mu.Lock()
	old := catalog.byID[ch.Id]
	if !success && old.scope == next.scope && now.Before(old.expires) &&
		(status == 0 || status == 200 || status == 408 || status == 429 || status >= 500) {
		next = old
	}
	catalog.byID[ch.Id] = next
	catalog.mu.Unlock()
	// Upstream responses and errors may contain private data.
	if !success {
		common.SysLog(common.LogText("codex catalog: channel=%d status=%d using_previous=%t", ch.Id, status, now.Before(next.expires)))
	} else if !now.Before(old.expires) || old.scope != next.scope || !maps.Equal(old.names, next.names) {
		common.SysLog(common.LogText("codex catalog: channel=%d available=%d enabled=%d", ch.Id, len(items), len(next.names)))
	}
}

// A specific model denial supersedes the last poll for this credential only.
// Copy on write: selectors may still hold an immutable snapshot. Retry, pin
// and streaming policies remain in the existing relay, with no extra replay.
func (catalog *codexCatalog) reject(id int, key, name string, status int, code string) {
	if status != 400 && status != 403 && status != 404 {
		return
	}
	switch code {
	case "model_not_found", "model_not_supported", "unsupported_model", "model_access_denied", "model_not_available":
	default:
		return
	}
	catalog.mu.Lock()
	defer catalog.mu.Unlock()
	entry, ok := catalog.byID[id]
	if !ok || key == "" || entry.keyHash != sha256.Sum256([]byte(key)) {
		return
	}
	grant, ok := entry.names[name]
	if !ok {
		grant, ok = entry.names[ratio_setting.RoutingMatchModelName(name)]
	}
	if !ok {
		return
	}
	entry.names = maps.Clone(entry.names)
	maps.DeleteFunc(entry.names, func(_ string, g codexGrant) bool { return g.target == grant.target })
	catalog.byID[id] = entry
}

func readCodexCatalog(ch *model.Channel) (int, []codexModel, error) {
	if ch.Type != constant.ChannelTypeCodex || ch.ChannelInfo.IsMultiKey {
		return 0, nil, fmt.Errorf("one Codex account per channel required")
	}
	key, err := parseCodexOAuthKey(ch.Key)
	if err != nil {
		return 0, nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	baseURL, client, version, err := codexCatalogClient(ctx, ch)
	if err != nil {
		return 0, nil, err
	}
	// Existing credential refresh owns any OAuth renewal. Discovery is read-only.
	return fetchCodexCatalog(ctx, client, baseURL, key, version, ch)
}

func (catalog *codexCatalog) refresh(changedOnly bool) error {
	const batch = 100
	seen := map[int]bool{}
	for offset := 0; ; offset += batch {
		rows, err := model.GetChannelsByType(offset, batch, true, constant.ChannelTypeCodex)
		if err != nil {
			return err
		}
		var ids []int
		for _, ch := range rows {
			if ch.Status == common.ChannelStatusEnabled && !ch.ChannelInfo.IsMultiKey && !seen[ch.Id] {
				ids = append(ids, ch.Id)
			}
		}
		if len(ids) > 0 {
			channels, err := model.GetChannelsByIds(ids)
			if err != nil {
				return err
			}
			var wg sync.WaitGroup
			limit := make(chan struct{}, 4)
			for _, ch := range channels {
				if ch.Type != constant.ChannelTypeCodex || ch.Status != common.ChannelStatusEnabled || ch.ChannelInfo.IsMultiKey {
					continue
				}
				seen[ch.Id] = true
				if changedOnly {
					catalog.mu.RLock()
					old, exists := catalog.byID[ch.Id]
					catalog.mu.RUnlock()
					if exists && old.scope == codexScope(ch) {
						continue
					}
				}
				limit <- struct{}{}
				wg.Go(func() {
					defer func() { <-limit }()
					status, items, err := readCodexCatalog(ch)
					catalog.record(ch, items, status, err, time.Now())
				})
			}
			wg.Wait()
		}
		if len(rows) < batch {
			break
		}
	}
	catalog.mu.Lock()
	for id := range catalog.byID {
		if !seen[id] {
			delete(catalog.byID, id)
		}
	}
	catalog.mu.Unlock()
	return nil
}

// Each serving node keeps its own read-only catalog; no network access from
// selection, DB transactions or channel-cache locks. Coalesce wakeups on edits.
func StartCodexCatalog() {
	model.CodexCatalogAllows = liveCodex.allows
	go func() {
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		changedOnly := false
		for {
			if liveCodex.refresh(changedOnly) != nil {
				common.SysLog(common.LogText("codex catalog: channel list unavailable"))
			}
			select {
			case <-ticker.C:
				changedOnly = false
			case <-liveCodex.wake:
				changedOnly = true
				time.Sleep(2 * time.Second)
			}
		}
	}()
}

func RefreshChangedCodexChannels() {
	select {
	case liveCodex.wake <- struct{}{}:
	default:
	}
}

func filterCodexCatalog(groups []string, names []string) []string {
	if model.CodexCatalogAllows == nil || len(names) == 0 {
		return names
	}
	abilities, err := model.GetAllEnableAbilityWithChannels()
	if err != nil {
		return nil
	}
	return liveCodex.visible(groups, names, abilities)
}

// Preserve the order of the original, group-scoped union. Other providers
// may independently serve the same model. Hidden Codex models (auto-review
// and legacy sessions) remain callable explicitly without being advertised.
func (catalog *codexCatalog) visible(groups []string, names []string, abilities []model.AbilityWithChannel) []string {
	visible := map[string]bool{}
	now := time.Now()
	catalog.mu.RLock()
	defer catalog.mu.RUnlock()
	for _, ability := range abilities {
		if !slices.Contains(groups, ability.Group) {
			continue
		}
		entry := catalog.byID[ability.ChannelId]
		if ability.ChannelType != constant.ChannelTypeCodex ||
			(now.Before(entry.expires) && entry.names[ability.Model].listed) {
			visible[ability.Model] = true
		}
	}
	out := make([]string, 0, len(names))
	for _, name := range names {
		if visible[name] {
			out = append(out, name)
		}
	}
	return out
}
