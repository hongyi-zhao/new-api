package model

import (
	"crypto/sha256"
	"fmt"
	"maps"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
)

// A failed key must not disable sibling keys or a newly replaced credential.
// Only digests and deadlines are kept in memory. A separate observation for
// quota allows a refill to clear it without overriding a server Retry-After.
type relayScope struct {
	credential [32]byte
	model      string
	quota      bool
}

var relayPauses = struct {
	sync.RWMutex
	until   map[relayScope]time.Time
	cleanup time.Time
}{until: make(map[relayScope]time.Time)}

func RelayCredential(id int, baseURL, key string) [32]byte {
	return sha256.Sum256([]byte(fmt.Sprintf("%d\x00%s\x00%s", id, baseURL, key)))
}

func PauseRelayKey(credential [32]byte, name string, until time.Time) {
	setRelayPause(relayScope{credential: credential, model: ratio_setting.RoutingMatchModelName(name)}, until)
}

func ObserveRelayQuota(channel *Channel, until time.Time) {
	setRelayPause(relayScope{credential: RelayCredential(channel.Id, channel.GetBaseURL(), channel.Key), quota: true}, until)
}

func setRelayPause(scope relayScope, until time.Time) {
	now := time.Now()
	relayPauses.Lock()
	defer relayPauses.Unlock()
	if !now.Before(relayPauses.cleanup) {
		maps.DeleteFunc(relayPauses.until, func(_ relayScope, end time.Time) bool { return !now.Before(end) })
		relayPauses.cleanup = now.Add(time.Minute)
	}
	if !scope.quota && !until.After(relayPauses.until[scope]) {
		return
	}
	if until.After(now) {
		relayPauses.until[scope] = until
	} else {
		delete(relayPauses.until, scope)
	}
}

func (ch *Channel) relayKeyAvailable(key, name string, filters []dto.ChannelFilter) bool {
	credential := RelayCredential(ch.Id, ch.GetBaseURL(), key)
	for _, filter := range filters {
		if filter.Kind == dto.FilterFailedRelayKey && filter.FailedRelayKey == credential {
			return false
		}
	}
	now := time.Now()
	scope := relayScope{credential: credential, model: ratio_setting.RoutingMatchModelName(name)}
	relayPauses.RLock()
	defer relayPauses.RUnlock()
	return !now.Before(relayPauses.until[scope]) &&
		!now.Before(relayPauses.until[relayScope{credential: credential}]) &&
		!now.Before(relayPauses.until[relayScope{credential: credential, quota: true}])
}

func (ch *Channel) hasRelayKey(name string, filters []dto.ChannelFilter) bool {
	if !ch.ChannelInfo.IsMultiKey {
		return ch.relayKeyAvailable(ch.Key, name, filters)
	}
	for idx, key := range ch.GetKeys() {
		status, set := ch.ChannelInfo.MultiKeyStatusList[idx]
		if (!set || status == common.ChannelStatusEnabled) && ch.relayKeyAvailable(key, name, filters) && ch.keyServesModel(key, name) {
			return true
		}
	}
	return false
}
