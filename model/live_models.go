package model

import (
	"cmp"
	"slices"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/pkg/jsplugin"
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
// credential, in MODEL_FETCHABLE_TYPES of the web form too. A task plugin
// channel joins them when its plugin has a model list route. Every other type
// keeps serving its configured models.
var liveModelTypes = []int{
	constant.ChannelTypeOpenAI, constant.ChannelTypeOllama, constant.ChannelTypeAnthropic, constant.ChannelTypeAli,
	constant.ChannelTypeOpenRouter, constant.ChannelTypeTencent, constant.ChannelTypeGemini, constant.ChannelTypeMoonshot,
	constant.ChannelTypeZhipu_v4, constant.ChannelTypePerplexity, constant.ChannelTypeLingYiWanWu, constant.ChannelTypeCohere,
	constant.ChannelTypeMiniMax, constant.ChannelTypeSiliconFlow, constant.ChannelTypeMistral, constant.ChannelTypeDeepSeek,
	constant.ChannelTypeVolcEngine, constant.ChannelTypeXinference, constant.ChannelTypeXai, constant.ChannelTypeCodex,
	constant.ChannelTypeAdvancedCustom, constant.ChannelTypeSub2API, constant.ChannelTypeNewAPI, constant.ChannelTypeVLLM,
	constant.ChannelTypeSGLang,
}

func HasLiveModels(channelType int) bool {
	return slices.Contains(liveModelTypes, channelType)
}

// HasLiveModels reports a channel whose models come from its upstream's list.
func (ch *Channel) HasLiveModels() bool {
	if ch.Type != constant.ChannelTypeTaskPlugin {
		return HasLiveModels(ch.Type)
	}
	var setting dto.ChannelSettings
	if ch.Setting == nil || common.UnmarshalJsonStr(*ch.Setting, &setting) != nil {
		return false
	}
	plugin, ok := jsplugin.DefaultRegistry.Get(setting.TaskPluginKey)
	if ok {
		_, ok = plugin.Meta.ModelListRoute()
	}
	return ok
}

func (ch *Channel) usesLiveModels() bool {
	return LiveModels != nil && ch.HasLiveModels()
}

// ServesUpstreamModels reports whether the channel serves every model its
// upstream lists: when told so, or when it is told nothing and names no model.
// Reading it never repairs settings.
func (ch *Channel) ServesUpstreamModels() bool {
	var settings dto.ChannelOtherSettings
	if !ch.HasLiveModels() || ch.OtherSettings != "" && common.UnmarshalJsonStr(ch.OtherSettings, &settings) != nil {
		return false
	}
	if settings.ServeUpstreamModels != nil {
		return *settings.ServeUpstreamModels
	}
	return ch.namesNoModel()
}

func (ch *Channel) namesNoModel() bool {
	return strings.Trim(ch.Models, ", ") == ""
}

// CloseEmptiedModels keeps a restriction that lost its last model from opening
// the channel to everything its upstream lists.
func (ch *Channel) CloseEmptiedModels() {
	var settings dto.ChannelOtherSettings
	if !ch.namesNoModel() || !ch.HasLiveModels() || ch.OtherSettings != "" && common.UnmarshalJsonStr(ch.OtherSettings, &settings) != nil {
		return
	}
	if settings.ServeUpstreamModels == nil {
		settings.ServeUpstreamModels = new(false)
		ch.SetOtherSettings(settings)
	}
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
	err := DB.Where("type IN ? AND status = ?", append(slices.Clone(liveModelTypes), constant.ChannelTypeTaskPlugin), common.ChannelStatusEnabled).
		Order("id").Find(&channels).Error
	return slices.DeleteFunc(channels, func(ch *Channel) bool { return !ch.HasLiveModels() }), err
}

func liveChannels() ([]*Channel, error) {
	if !common.MemoryCacheEnabled {
		return GetLiveModelChannels()
	}
	channelSyncLock.RLock()
	defer channelSyncLock.RUnlock()
	var channels []*Channel
	for _, ch := range channelsIDM {
		if ch.Status == common.ChannelStatusEnabled && ch.HasLiveModels() {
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
	published := make(map[int]map[string]bool, len(channels)) // a channel not in it is gone, or has no list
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
		names, live := published[row.ChannelId]
		if (live || HasLiveModels(row.ChannelType)) && !names[row.Model] {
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

// liveAbilities are the models the live channels of one type publish in groups.
func liveAbilities(groups []string, channelType int) (map[int][]Ability, error) {
	if LiveModels == nil {
		return nil, nil
	}
	channels, err := liveChannels()
	if err != nil {
		return nil, err
	}
	abilities := make(map[int][]Ability)
	for _, ch := range channels {
		if ch.Type != channelType {
			continue
		}
		abilities[ch.Id] = nil
		for _, group := range ch.GetGroups() {
			if !slices.Contains(groups, group) {
				continue
			}
			for _, name := range ch.publishedModels() {
				abilities[ch.Id] = append(abilities[ch.Id], ch.liveAbility(group, name))
			}
		}
	}
	return abilities, nil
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
