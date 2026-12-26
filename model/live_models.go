package model

import (
	"cmp"
	"slices"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
)

// LiveModelState is what the current upstream list says about one model.
type LiveModelState int

const (
	// LiveModelUnknown: no usable list yet, so the answer is temporary.
	LiveModelUnknown LiveModelState = iota
	LiveModelAbsent
	LiveModelServed
)

// LiveModelCatalog knows the model list each credential received from its
// upstream. It must answer from memory: the channel selector calls it while
// holding channelSyncLock.
type LiveModelCatalog interface {
	State(ch *Channel, key, name string) LiveModelState
	Published(ch *Channel, key string) []string
}

// LiveModels is registered once before serving.
var LiveModels LiveModelCatalog

// liveModelTypes are the channel types whose upstream lists its models per
// credential. Every other type keeps serving its configured models.
var liveModelTypes = []int{constant.ChannelTypeOpenAI, constant.ChannelTypeAnthropic, constant.ChannelTypeCodex}

func HasLiveModels(channelType int) bool {
	return slices.Contains(liveModelTypes, channelType)
}

func (ch *Channel) usesLiveModels() bool {
	return LiveModels != nil && HasLiveModels(ch.Type)
}

// ServesUpstreamModels reports the per-channel switch that adds every model
// the upstream lists to the configured ones. Reading it never repairs settings.
func (ch *Channel) ServesUpstreamModels() bool {
	if !HasLiveModels(ch.Type) || !strings.Contains(ch.OtherSettings, "serve_upstream_models") {
		return false
	}
	var settings dto.ChannelOtherSettings
	return common.UnmarshalJsonStr(ch.OtherSettings, &settings) == nil && settings.ServeUpstreamModels
}

// UsableKeys lists the credentials that may serve requests.
func (ch *Channel) UsableKeys() []string {
	if !ch.ChannelInfo.IsMultiKey {
		return []string{ch.Key}
	}
	var usable []string
	for idx, key := range ch.GetKeys() {
		status, set := ch.ChannelInfo.MultiKeyStatusList[idx]
		if strings.TrimSpace(key) != "" && (!set || status == common.ChannelStatusEnabled) {
			usable = append(usable, key)
		}
	}
	return usable
}

// KeyModelState judges one key. Lists are only kept for enabled channels, so
// the recovery test of a disabled one is not held back by them.
func (ch *Channel) KeyModelState(key, name string) LiveModelState {
	if !ch.usesLiveModels() || ch.Status != common.ChannelStatusEnabled {
		return LiveModelServed
	}
	return LiveModels.State(ch, key, name)
}

func (ch *Channel) keyServesModel(key, name string) bool {
	return ch.KeyModelState(key, name) == LiveModelServed
}

func (ch *Channel) liveModelState(name string) LiveModelState {
	if ch == nil || !ch.usesLiveModels() {
		return LiveModelServed
	}
	state := LiveModelAbsent
	if ch.Status != common.ChannelStatusEnabled {
		return state
	}
	for _, key := range ch.UsableKeys() {
		switch LiveModels.State(ch, key, name) {
		case LiveModelServed:
			return LiveModelServed
		case LiveModelUnknown:
			state = LiveModelUnknown
		}
	}
	return state
}

func (ch *Channel) publishedModels() []string {
	var names []string
	seen := map[string]bool{}
	for _, key := range ch.UsableKeys() {
		for _, name := range LiveModels.Published(ch, key) {
			if !seen[name] {
				seen[name] = true
				names = append(names, name)
			}
		}
	}
	return names
}

// GetLiveModelChannels reads the enabled channels whose lists are kept live.
func GetLiveModelChannels() ([]*Channel, error) {
	var channels []*Channel
	err := DB.Where("type IN ? AND status = ?", liveModelTypes, common.ChannelStatusEnabled).Order("id").Find(&channels).Error
	return channels, err
}

func liveChannels() ([]*Channel, error) {
	if !common.MemoryCacheEnabled {
		return GetLiveModelChannels()
	}
	channelSyncLock.RLock()
	defer channelSyncLock.RUnlock()
	var channels []*Channel
	for _, ch := range channelsIDM {
		if HasLiveModels(ch.Type) && ch.Status == common.ChannelStatusEnabled {
			channels = append(channels, ch)
		}
	}
	slices.SortFunc(channels, func(a, b *Channel) int { return a.Id - b.Id })
	return channels, nil
}

// addUpstreamModelChannels extends the candidates for a routing name with the
// group's channels that serve whatever their upstream lists. The live state of
// each one is judged with the other filters. Caller holds channelSyncLock.
func addUpstreamModelChannels(group string, ids []int) []int {
	merged := ids
	for _, id := range upstreamModelChannelIDs {
		ch := channelsIDM[id]
		if ch == nil || ch.Status != common.ChannelStatusEnabled || slices.Contains(ids, id) || !slices.Contains(ch.GetGroups(), group) {
			continue
		}
		merged = append(slices.Clip(merged), id)
	}
	return merged
}

// upstreamModelAbilities is the same extension for selection from the database.
func upstreamModelAbilities(group, name string, existing []Ability) ([]Ability, error) {
	if LiveModels == nil {
		return existing, nil
	}
	channels, err := GetLiveModelChannels()
	if err != nil {
		return nil, err
	}
	for _, ch := range channels {
		if !ch.ServesUpstreamModels() || !slices.Contains(ch.GetGroups(), group) ||
			slices.ContainsFunc(existing, func(a Ability) bool { return a.ChannelId == ch.Id }) {
			continue
		}
		existing = append(existing, ch.liveAbility(group, name))
	}
	return existing, nil
}

func (ch *Channel) liveAbility(group, name string) Ability {
	return Ability{Group: group, Model: name, ChannelId: ch.Id, Enabled: true, Priority: new(ch.GetPriority()), Weight: uint(ch.GetWeight()), Tag: ch.Tag}
}

// servesUpstreamModel reports a channel that needs no stored ability for name.
func (ch *Channel) servesUpstreamModel(group, name string) bool {
	return ch != nil && LiveModels != nil && ch.ServesUpstreamModels() &&
		slices.Contains(ch.GetGroups(), group) && ch.liveModelState(name) == LiveModelServed
}

// LiveModelsPending reports whether a channel of groups that may serve name is
// still waiting for a usable list. An empty name asks about any list.
func LiveModelsPending(groups []string, name string) (bool, error) {
	if LiveModels == nil {
		return false, nil
	}
	channels, err := liveChannels()
	if err != nil {
		return false, err
	}
	normalized := ratio_setting.RoutingMatchModelName(name)
	for _, ch := range channels {
		if !slices.ContainsFunc(ch.GetGroups(), func(group string) bool { return slices.Contains(groups, group) }) {
			continue
		}
		candidate := name == "" || ch.ServesUpstreamModels() || slices.ContainsFunc(ch.GetModels(), func(configured string) bool {
			configured = strings.TrimSpace(configured)
			return configured == name || configured == normalized
		})
		if candidate && ch.liveModelState(name) == LiveModelUnknown {
			return true, nil
		}
	}
	return false, nil
}

// withLiveModels replaces the stored rows of live channels by what their
// credentials are offered now, including the models no administrator typed in.
func withLiveModels(stored []AbilityWithChannel) ([]AbilityWithChannel, error) {
	if LiveModels == nil {
		return stored, nil
	}
	channels, err := liveChannels()
	if err != nil {
		return nil, err
	}
	published := make(map[int]map[string]bool, len(channels))
	for _, ch := range channels {
		names := map[string]bool{}
		for _, name := range ch.publishedModels() {
			names[name] = true
		}
		published[ch.Id] = names
	}
	rows := make([]AbilityWithChannel, 0, len(stored))
	seen := make(map[Ability]bool)
	for _, row := range stored {
		if HasLiveModels(row.ChannelType) && !published[row.ChannelId][row.Model] {
			continue
		}
		rows = append(rows, row)
		seen[Ability{Group: row.Group, Model: row.Model, ChannelId: row.ChannelId}] = true
	}
	for _, ch := range channels {
		if !ch.ServesUpstreamModels() {
			continue
		}
		for _, name := range ch.publishedModels() {
			for _, group := range ch.GetGroups() {
				key := Ability{Group: group, Model: name, ChannelId: ch.Id}
				if !seen[key] {
					seen[key] = true
					rows = append(rows, AbilityWithChannel{Ability: ch.liveAbility(group, name), ChannelType: ch.Type})
				}
			}
		}
	}
	return rows, nil
}

// upstreamModelRows are the rows withLiveModels adds to the stored ones, those
// of the preferred channels first.
func upstreamModelRows() []AbilityWithChannel {
	rows, err := withLiveModels(nil)
	if err != nil {
		common.SysLog(common.LogText("live models: channel list unavailable"))
	}
	slices.SortStableFunc(rows, func(a, b AbilityWithChannel) int { return cmp.Compare(*b.Priority, *a.Priority) })
	return rows
}
