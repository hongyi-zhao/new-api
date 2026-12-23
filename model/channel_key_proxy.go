package model

import (
	"errors"
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"strconv"
	"strings"
)

// References stay on the same credential after reordering or deleting a sibling.
// A slot number alone would carry a previous owner's route to a replacement key.
func (ch *Channel) KeyProxyRef(key string) string {
	return common.GenerateHMAC("channel-proxy/v1:" + strconv.Itoa(ch.Id) + ":" + strings.TrimSpace(key))
}

// SettingForKey never writes into the channel cache. Each retry chooses again.
func (ch *Channel) SettingForKey(key string) dto.ChannelSettings {
	s := ch.GetSetting()
	if ch.ChannelInfo.IsMultiKey && len(ch.ChannelInfo.KeyProxyRoutes) > 0 && key != "" {
		if via := ch.ChannelInfo.KeyProxyRoutes[ch.KeyProxyRef(key)]; via != "" {
			s.Proxy = via
		}
	}
	return s
}

func (ch *Channel) WithKeyRoute(key string) *Channel {
	if !ch.ChannelInfo.IsMultiKey || len(ch.ChannelInfo.KeyProxyRoutes) == 0 {
		return ch
	}
	local := *ch
	local.SetSetting(ch.SettingForKey(key))
	return &local
}

// Change under UpdateChannelLocked after verifying the reference that the
// administrator actually saw. ChannelInfo is returned by list APIs, so keep
// passwords and tokens out of it.
func (ch *Channel) SetKeyProxy(index int, expected, route string) error {
	keys := ch.GetKeys()
	if !ch.ChannelInfo.IsMultiKey || index < 0 || index >= len(keys) || strings.TrimSpace(keys[index]) == "" ||
		expected != ch.KeyProxyRef(keys[index]) {
		return errors.New("key changed, refresh the key list")
	}
	route = strings.TrimSpace(route)
	if route == "" {
		delete(ch.ChannelInfo.KeyProxyRoutes, expected)
		return nil
	}
	if len(route) > 2048 {
		return errors.New("proxy URL too long")
	}
	if route != "direct" {
		u, err := common.ParseProxyURLStrict(route)
		if err != nil || u == nil || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
			return errors.New("expected a proxy endpoint without credentials")
		}
	}
	if ch.ChannelInfo.KeyProxyRoutes == nil {
		ch.ChannelInfo.KeyProxyRoutes = map[string]string{}
	}
	ch.ChannelInfo.KeyProxyRoutes[expected] = route
	return nil
}

func (ch *Channel) pruneKeyProxies() {
	if len(ch.ChannelInfo.KeyProxyRoutes) == 0 {
		return
	}
	live := make(map[string]string)
	for _, key := range ch.GetKeys() {
		ref := ch.KeyProxyRef(key)
		if route, ok := ch.ChannelInfo.KeyProxyRoutes[ref]; ok {
			live[ref] = route
		}
	}
	ch.ChannelInfo.KeyProxyRoutes = live
}
