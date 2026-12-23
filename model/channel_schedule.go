package model

import (
	"maps"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
)

// ChannelSchedule is one validated request-policy option, so the strategy and
// its channel-specific hints change atomically. None of these are prices,
// entitlements, or overrides of the request's pins and channel filters.
type channelSchedule struct {
	Strategy    string        `json:"strategy"`
	PreferredID int           `json:"preferred_id,omitempty"`
	Channels    []channelHint `json:"channels"`
	byID        map[int]channelHint
}

type channelHint struct {
	ID        int      `json:"channel_id"`
	Remaining *float64 `json:"remaining,omitempty"`
	ResetAt   int64    `json:"reset_at,omitempty"`
	ExpiresAt int64    `json:"expires_at,omitempty"`
	Free      *bool    `json:"free,omitempty"`
	Cost      *float64 `json:"cost,omitempty"`
	order     int
}

func (s *channelSchedule) parse(raw string) error {
	invalid := common.NewMessage("Invalid channel scheduling settings")
	if len(raw) > 65535 || common.UnmarshalJsonStr(raw, s) != nil || s.PreferredID < 0 {
		return invalid
	}
	switch s.Strategy {
	case "default", "drain", "balance", "reset", "expiry", "free", "cost":
	case "preferred":
		if s.PreferredID == 0 {
			return invalid
		}
	default:
		return invalid
	}
	s.byID = make(map[int]channelHint, len(s.Channels))
	for i, hint := range s.Channels {
		const maxUnixSeconds = 253402300799
		if hint.ID <= 0 || s.byID[hint.ID].ID != 0 ||
			hint.ExpiresAt < 0 || hint.ExpiresAt > maxUnixSeconds ||
			hint.ResetAt < 0 || hint.ResetAt > maxUnixSeconds ||
			(hint.Remaining != nil && (*hint.Remaining < 0 || *hint.Remaining > 100 || hint.ResetAt == 0)) ||
			(hint.Cost != nil && *hint.Cost < 0) {
			return invalid
		}
		hint.order = i + 1
		s.byID[hint.ID] = hint
	}
	return nil
}

// QuotaWindow is a provider's observed percentage, not a wallet balance.
// Zero ResetAt means the provider did not report a deadline.
type QuotaWindow struct {
	Remaining float64
	ResetAt   int64
}

type channelObservation struct {
	credential [32]byte
	validUntil int64
	plan       string
	windows    []QuotaWindow
}

var channelObservations = struct {
	sync.RWMutex
	byID    map[int]channelObservation
	cleanup int64
}{byID: make(map[int]channelObservation)}

// ObserveChannelUsage runs on successful upstream reads, never on selection.
// A multi-key channel cannot inherit one of its credentials' quota or plan.
func ObserveChannelUsage(ch *Channel, plan string, windows []QuotaWindow) {
	if ch == nil || ch.ChannelInfo.IsMultiKey {
		return
	}
	now := time.Now().Unix()
	entry := channelObservation{
		credential: RelayCredential(ch.Id, ch.GetBaseURL(), ch.Key),
		validUntil: now + 300,
		plan:       strings.TrimSpace(plan),
		windows:    slices.Clone(windows),
	}
	channelObservations.Lock()
	defer channelObservations.Unlock()
	if channelObservations.cleanup <= now {
		maps.DeleteFunc(channelObservations.byID, func(_ int, item channelObservation) bool { return item.validUntil <= now })
		channelObservations.cleanup = now + 60
	}
	channelObservations.byID[ch.Id] = entry
}

func (hint channelHint) withObservation(ch *Channel, now int64) channelHint {
	if hint.ResetAt <= now {
		hint.ResetAt = 0
		hint.Remaining = nil
	}
	channelObservations.RLock()
	item, ok := channelObservations.byID[ch.Id]
	channelObservations.RUnlock()
	if !ok || item.validUntil <= now || ch.ChannelInfo.IsMultiKey ||
		item.credential != RelayCredential(ch.Id, ch.GetBaseURL(), ch.Key) {
		return hint
	}
	if item.plan != "" {
		free := strings.EqualFold(item.plan, "free")
		hint.Free = &free
	}
	// The tightest active window is the usable fraction. An unused window
	// does not gain capacity when it resets, so ignore it for reset ordering.
	var earliest int64
	remaining := math.Inf(1)
	for _, w := range item.windows {
		if !(w.Remaining >= 0 && w.Remaining <= 100) || (w.ResetAt != 0 && w.ResetAt <= now) {
			continue
		}
		remaining = min(remaining, w.Remaining)
		if w.Remaining < 100 && w.ResetAt > now && (earliest == 0 || w.ResetAt < earliest) {
			earliest = w.ResetAt
		}
	}
	if remaining <= 100 {
		hint.Remaining = &remaining
		hint.ResetAt = earliest
	}
	return hint
}

// Lower scores win. Unknown facts tie at infinity, allowing the existing
// weighted selector to break ties or handle a pool with no reliable signal.
func (s *channelSchedule) score(ch *Channel, now int64) float64 {
	hint := s.byID[ch.Id]
	switch s.Strategy {
	case "preferred":
		if ch.Id == s.PreferredID {
			return 0
		}
	case "drain":
		if hint.order > 0 {
			return float64(hint.order)
		}
		return float64(len(s.byID)) + float64(ch.Id)
	case "expiry":
		if hint.ExpiresAt > now {
			return float64(hint.ExpiresAt)
		}
	case "cost":
		if hint.Cost != nil {
			return *hint.Cost
		}
	case "balance", "reset", "free":
		hint = hint.withObservation(ch, now)
		switch s.Strategy {
		case "balance":
			if hint.Remaining != nil && *hint.Remaining > 0 {
				return -*hint.Remaining
			}
		case "reset":
			if hint.ResetAt > now && (hint.Remaining == nil || *hint.Remaining > 0 && *hint.Remaining < 100) {
				return float64(hint.ResetAt)
			}
		case "free":
			if hint.Free != nil && *hint.Free {
				return 0
			}
		}
	}
	return math.Inf(1)
}

// The caller has already selected the group, model, filters and retry
// priority. Never broaden the candidate set, change weights or perform I/O.
func scheduledChannels[T any](items []T, channel func(T) *Channel) []T {
	policy := requestPolicySnapshot.Load()
	if len(items) < 2 || policy == nil || policy.schedule.Strategy == "default" {
		return items
	}
	now := time.Now().Unix()
	best := math.Inf(1)
	winners := make([]T, 0, len(items))
	for _, item := range items {
		ch := channel(item)
		if ch == nil {
			return items
		}
		score := policy.schedule.score(ch, now)
		if score < best {
			winners = winners[:0]
			best = score
		}
		if score == best {
			winners = append(winners, item)
		}
	}
	return winners
}
