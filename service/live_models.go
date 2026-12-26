package service

import (
	"context"
	"crypto/sha256"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/QuantumNous/new-api/setting/reasoning"

	"github.com/samber/lo"
	"github.com/tidwall/gjson"
)

const (
	liveModelsRefresh = time.Minute
	liveModelsRetry   = 15 * time.Second
	liveModelsExpiry  = 5 * time.Minute
	liveModelsTimeout = 15 * time.Second
)

// LiveModel is one entry of an upstream model list. An unlisted one can be
// called by name but is not advertised.
type LiveModel struct {
	ID     string
	Listed bool
}

// LiveModelLister reads the complete model list of one credential without
// running inference. The status is 0 when no HTTP answer arrived.
type LiveModelLister func(ctx context.Context, ch *model.Channel, key string) (status int, models []LiveModel, err error)

type liveGrant struct {
	target string
	listed bool
}

// liveModelEntry is what one credential was last told. Entries are immutable:
// a change stores a new one, so readers may keep the one they found.
type liveModelEntry struct {
	channel  int
	key      [32]byte
	models   []LiveModel
	unlisted bool // the upstream has no list endpoint
	denied   bool
	expires  time.Time
	status   int  // the last answer
	usable   bool // whether models could be served after it

	// Derived from models and the channel's own configuration.
	scope     [32]byte
	names     map[string]liveGrant
	published []string
}

type liveModelPoll struct {
	due  time.Time
	busy bool
}

// LiveModelCatalog keeps the model list of every credential in memory. No
// credentials or entitlement changes are written to the DB, and selection never
// waits for the network: requests only read, one background loop fetches.
type LiveModelCatalog struct {
	mu      sync.RWMutex
	entries map[[32]byte]*liveModelEntry
	polls   map[[32]byte]liveModelPoll
	list    LiveModelLister
	slots   chan struct{}
	wake    atomic.Bool
}

// NewLiveModelCatalog reads Codex accounts itself; list reads the other types.
func NewLiveModelCatalog(list LiveModelLister) *LiveModelCatalog {
	return &LiveModelCatalog{
		entries: make(map[[32]byte]*liveModelEntry),
		polls:   make(map[[32]byte]liveModelPoll),
		slots:   make(chan struct{}, 16),
		list: func(ctx context.Context, ch *model.Channel, key string) (int, []LiveModel, error) {
			if ch.Type == constant.ChannelTypeCodex {
				return listCodexModels(ctx, ch, key)
			}
			return list(ctx, ch, key)
		},
	}
}

var liveModels = NewLiveModelCatalog(nil)

// liveCredentialID changes with everything that can change the upstream's
// answer, so a new key or base URL never inherits the previous list.
func liveCredentialID(ch *model.Channel, key string) [32]byte {
	var organization, headers string
	if ch.OpenAIOrganization != nil {
		organization = *ch.OpenAIOrganization
	}
	if ch.HeaderOverride != nil {
		headers = *ch.HeaderOverride
	}
	parts := []string{strconv.Itoa(ch.Id), strconv.Itoa(ch.Type), ch.GetBaseURL(), organization, headers, strings.TrimSpace(key)}
	// These types configure where and how the list is read.
	switch ch.Type {
	case constant.ChannelTypeAdvancedCustom, constant.ChannelTypeVLLM, constant.ChannelTypeSGLang:
		parts = append(parts, gjson.Get(ch.OtherSettings, "advanced_custom").Raw)
	case constant.ChannelTypeTaskPlugin:
		parts = append(parts, gjson.Get(lo.FromPtr(ch.Setting), "task_plugin_key").Raw,
			gjson.Get(ch.OtherSettings, "plugin_config").Raw, gjson.Get(ch.OtherSettings, "plugin_routes").Raw)
	}
	return sha256.Sum256([]byte(strings.Join(parts, "\x00")))
}

func liveNameScope(ch *model.Channel) [32]byte {
	return sha256.Sum256([]byte(ch.Models + "\x00" + ch.GetModelMapping() + "\x00" + ch.OtherSettings))
}

// resolveLiveName finds the upstream model that serves name. Follow the relay's
// chained mappings, including aliases with @ modifiers. A cycle or a model the
// upstream does not list must never expand access.
func resolveLiveName(channelType int, name string, mapped map[string]string, upstream map[string]bool) (liveGrant, bool) {
	target := name
	for range len(mapped) + 1 {
		base := reasoning.BaseModelName(target)
		next := mapped[target]
		if next == "" {
			next = mapped[base]
		}
		if next != "" && next != target {
			target = next
			continue
		}
		for _, sent := range []string{target, base, upstreamModelName(channelType, target)} {
			if listed, ok := upstream[sent]; ok {
				return liveGrant{sent, listed}, true
			}
		}
		return liveGrant{}, false
	}
	return liveGrant{}, false
}

// upstreamModelName is the listed model that answers to name: an adaptor takes
// some switches off its end, and Ollama completes a bare name.
func upstreamModelName(channelType int, name string) string {
	switch {
	case channelType == constant.ChannelTypeOllama && !strings.Contains(name, ":"):
		return name + ":latest"
	case channelType == constant.ChannelTypeXai && strings.HasSuffix(name, "-search"):
		return strings.TrimSuffix(name, "-search")
	case channelType == constant.ChannelTypeXai && strings.HasPrefix(name, "grok-3-mini"):
		return strings.TrimSuffix(strings.TrimSuffix(name, "-high"), "-low")
	case channelType == constant.ChannelTypeVolcEngine && strings.HasPrefix(name, "deepseek"):
		return strings.TrimSuffix(name, "-thinking")
	}
	return name
}

// withNames derives the names the channel serves from the upstream's list.
func (entry liveModelEntry) withNames(ch *model.Channel) *liveModelEntry {
	entry.scope = liveNameScope(ch)
	entry.names = map[string]liveGrant{}
	entry.published = nil
	mapped := map[string]string{}
	malformed := ch.GetModelMapping() != "" && common.UnmarshalJsonStr(ch.GetModelMapping(), &mapped) != nil
	upstream := make(map[string]bool, len(entry.models))
	for _, item := range entry.models {
		upstream[item.ID] = item.Listed
	}
	candidates := ch.GetModels()
	if ch.ServesUpstreamModels() && !entry.unlisted {
		candidates = append(candidates, slices.Sorted(maps.Keys(mapped))...)
		for _, item := range entry.models {
			candidates = append(candidates, item.ID)
		}
	}
	for _, raw := range candidates {
		name := strings.TrimSpace(raw)
		if _, done := entry.names[name]; done || name == "" {
			continue
		}
		// Without a list endpoint only the administrator's word is left.
		grant, ok := liveGrant{name, true}, entry.unlisted
		if !ok && !malformed {
			grant, ok = resolveLiveName(ch.Type, name, mapped, upstream)
		}
		if !ok {
			continue
		}
		entry.names[name] = grant
		if grant.listed {
			entry.published = append(entry.published, name)
		}
	}
	return &entry
}

// current returns the credential's usable entry, or nil and what its absence
// means.
func (catalog *LiveModelCatalog) current(ch *model.Channel, key string) (*liveModelEntry, model.LiveModelState) {
	if ch.Type == constant.ChannelTypeCodex && ch.ChannelInfo.IsMultiKey {
		return nil, model.LiveModelAbsent // one Codex account per channel
	}
	id := liveCredentialID(ch, key)
	catalog.mu.RLock()
	entry := catalog.entries[id]
	catalog.mu.RUnlock()
	switch {
	case entry == nil:
		catalog.wake.Store(true)
		return nil, model.LiveModelUnknown
	case entry.denied:
		return nil, model.LiveModelAbsent
	case !time.Now().Before(entry.expires):
		return nil, model.LiveModelUnknown
	case entry.scope == liveNameScope(ch):
		return entry, model.LiveModelServed
	}
	// The administrator edited the channel; the upstream's list still holds.
	next := entry.withNames(ch)
	catalog.mu.Lock()
	if catalog.entries[id] == entry {
		catalog.entries[id] = next
	}
	catalog.mu.Unlock()
	return next, model.LiveModelServed
}

func (catalog *LiveModelCatalog) State(ch *model.Channel, key, name string) model.LiveModelState {
	entry, state := catalog.current(ch, key)
	if entry == nil {
		return state
	}
	for _, served := range []string{name, ratio_setting.RoutingMatchModelName(name), upstreamModelName(ch.Type, name)} {
		if _, ok := entry.names[served]; ok {
			return model.LiveModelServed
		}
	}
	return model.LiveModelAbsent
}

func (catalog *LiveModelCatalog) Published(ch *model.Channel, key string) []string {
	if entry, _ := catalog.current(ch, key); entry != nil {
		return entry.published
	}
	return nil
}

// record stores one answer. A refusal withdraws the credential's models at
// once; a transient failure keeps its last list until that expires.
func (catalog *LiveModelCatalog) record(ch *model.Channel, key string, status int, models []LiveModel, err error, now time.Time) {
	id := liveCredentialID(ch, key)
	success := status == http.StatusOK && err == nil
	unlisted := ch.Type != constant.ChannelTypeCodex &&
		(status == http.StatusNotFound || status == http.StatusMethodNotAllowed || status == http.StatusNotImplemented)
	transient := !success && (status == 0 || status == http.StatusOK || status == http.StatusRequestTimeout ||
		status == http.StatusTooManyRequests || status >= http.StatusInternalServerError)
	next := &liveModelEntry{channel: ch.Id, key: sha256.Sum256([]byte(key)), status: status, denied: true}
	poll := liveModelPoll{due: now.Add(liveModelsRetry)}

	catalog.mu.Lock()
	old := catalog.entries[id]
	if old == nil {
		old = &liveModelEntry{}
	}
	switch {
	case success || unlisted:
		next.denied, next.unlisted, next.models, next.expires = false, unlisted, models, now.Add(liveModelsExpiry)
		next = next.withNames(ch)
		poll.due = now.Add(liveModelsRefresh)
	case transient:
		kept := *old
		kept.channel, kept.key, kept.status = next.channel, next.key, status
		next = &kept
	}
	next.usable = now.Before(next.expires)
	catalog.entries[id] = next
	catalog.polls[id] = poll
	catalog.mu.Unlock()

	changed := next.usable != old.usable || !slices.Equal(next.published, old.published)
	if changed {
		model.InvalidatePricingCache()
	}
	if changed || next.status != old.status || next.unlisted != old.unlisted || !maps.Equal(next.names, old.names) {
		// Upstream responses and errors may contain private data.
		common.SysLog(common.LogText("live models: channel=%d status=%d listed=%d enabled=%d usable=%t", ch.Id, status, len(next.models), len(next.names), next.usable))
	}
}

// reject withdraws a model its upstream has just denied, for this credential
// only, until the next poll. Retry, pin and streaming policies remain in the
// existing relay, with no extra replay.
func (catalog *LiveModelCatalog) reject(channelID int, key, name string, status int, code string) {
	if key == "" || status != http.StatusBadRequest && status != http.StatusForbidden && status != http.StatusNotFound {
		return
	}
	switch code {
	case "model_not_found", "model_not_supported", "unsupported_model", "model_access_denied", "model_not_available":
	default:
		return
	}
	hash := sha256.Sum256([]byte(key))
	catalog.mu.Lock()
	defer catalog.mu.Unlock()
	for id, entry := range catalog.entries {
		if entry.channel != channelID || entry.key != hash {
			continue
		}
		grant, ok := entry.names[name]
		if !ok {
			grant, ok = entry.names[ratio_setting.RoutingMatchModelName(name)]
		}
		if !ok {
			continue
		}
		next := *entry
		next.models = slices.DeleteFunc(slices.Clone(entry.models), func(item LiveModel) bool { return item.ID == grant.target })
		next.names = maps.Clone(entry.names)
		maps.DeleteFunc(next.names, func(_ string, g liveGrant) bool { return g.target == grant.target })
		next.published = slices.DeleteFunc(slices.Clone(entry.published), func(name string) bool { return entry.names[name] == grant })
		catalog.entries[id] = &next
	}
}

func (catalog *LiveModelCatalog) anyDue(now time.Time) bool {
	catalog.mu.RLock()
	defer catalog.mu.RUnlock()
	for _, poll := range catalog.polls {
		if !poll.busy && !now.Before(poll.due) {
			return true
		}
	}
	return false
}

// poll starts one fetch for every credential that is due, or for all of them.
// A credential whose fetch is still running is never asked twice.
func (catalog *LiveModelCatalog) poll(all bool) (*sync.WaitGroup, error) {
	channels, err := model.GetLiveModelChannels()
	if err != nil {
		return nil, err
	}
	var started sync.WaitGroup
	seen := map[[32]byte]bool{}
	now := time.Now()
	catalog.mu.Lock()
	defer catalog.mu.Unlock()
	for _, ch := range channels {
		if ch.Type == constant.ChannelTypeCodex && ch.ChannelInfo.IsMultiKey {
			continue
		}
		for _, key := range ch.UsableKeys() {
			id := liveCredentialID(ch, key)
			poll := catalog.polls[id]
			if seen[id] || poll.busy || !all && now.Before(poll.due) {
				seen[id] = true
				continue
			}
			seen[id] = true
			catalog.polls[id] = liveModelPoll{busy: true}
			started.Go(func() {
				catalog.slots <- struct{}{}
				defer func() { <-catalog.slots }()
				ctx, cancel := context.WithTimeout(context.Background(), liveModelsTimeout)
				defer cancel()
				status, models, err := catalog.list(ctx, ch, key)
				catalog.record(ch, key, status, models, err, time.Now())
			})
		}
	}
	maps.DeleteFunc(catalog.entries, func(id [32]byte, _ *liveModelEntry) bool { return !seen[id] })
	maps.DeleteFunc(catalog.polls, func(id [32]byte, poll liveModelPoll) bool { return !seen[id] && !poll.busy })
	return &started, nil
}

// Refresh is one pass that waits for its answers: every credential when all is
// set, else only those that are due.
func (catalog *LiveModelCatalog) Refresh(all bool) error {
	started, err := catalog.poll(all)
	if err == nil {
		started.Wait()
	}
	return err
}

// StartLiveModels keeps the model lists of this node current.
func StartLiveModels(list LiveModelLister) {
	liveModels = NewLiveModelCatalog(list)
	model.LiveModels = liveModels
	go func() {
		// Checking once a second also coalesces the wakeups of an edit.
		var next time.Time
		for ; ; time.Sleep(time.Second) {
			now := time.Now()
			if !liveModels.wake.Swap(false) && !liveModels.anyDue(now) && now.Before(next) {
				continue
			}
			next = now.Add(liveModelsRefresh)
			if _, err := liveModels.poll(false); err != nil {
				common.SysLog(common.LogText("live models: channel list unavailable"))
				time.Sleep(liveModelsRetry)
			}
		}
	}()
}

// RefreshChangedLiveModels asks for the lists of new or changed credentials.
func RefreshChangedLiveModels() {
	liveModels.wake.Store(true)
}

// liveGroupModels corrects the stored names of groups by the live lists: names
// no upstream offers now are dropped, those of channels serving their whole
// upstream list are added. Other providers may independently serve a name.
func liveGroupModels(groups []string, names []string) []string {
	if model.LiveModels == nil {
		return names
	}
	rows, err := model.GetAllEnableAbilityWithChannels()
	if err != nil {
		return nil
	}
	served := map[string]bool{}
	for _, row := range rows {
		if slices.Contains(groups, row.Group) && !served[row.Model] {
			served[row.Model] = true
			if !slices.Contains(names, row.Model) {
				names = append(names, row.Model)
			}
		}
	}
	return slices.DeleteFunc(names, func(name string) bool { return !served[name] })
}
