package model

import (
	"github.com/stretchr/testify/require"
	"testing"
)

func TestKeyProxyIsolationAndRotation(t *testing.T) {
	useScheduledChannelDatabase(t)
	settings := "{\"proxy\":\"http://pool.example:8080\"}"
	ch := &Channel{Type: 1, Name: "route", Key: "first\nsecond", Setting: &settings, ChannelInfo: ChannelInfo{IsMultiKey: true, MultiKeySize: 2}}
	require.NoError(t, DB.Create(ch).Error)
	first, second := ch.KeyProxyRef("first"), ch.KeyProxyRef("second")
	require.NotContains(t, first, "first")
	save := func(i int, ref, route string) error {
		_, err := UpdateChannelLocked(ch.Id, func(c *Channel) error { return c.SetKeyProxy(i, ref, route) })
		return err
	}
	require.Error(t, save(0, second, "direct"))
	require.Error(t, save(1, second, "ftp://example.org:1200"))
	require.Error(t, save(0, first, "http://user:secret@proxy.example:80"))
	require.NoError(t, save(0, first, "direct"))
	require.NoError(t, save(1, second, "socks5h://relay.example:1234"))
	stored, err := GetChannelById(ch.Id, true)
	require.NoError(t, err)
	require.Equal(t, "direct", stored.SettingForKey("first").Proxy)
	require.Equal(t, "socks5h://relay.example:1234", stored.WithKeyRoute("second").GetSetting().Proxy)
	require.Equal(t, "http://pool.example:8080", stored.GetSetting().Proxy)
	stored, err = UpdateChannelLocked(ch.Id, func(c *Channel) error { c.Key = "second\nreplacement"; return nil })
	require.NoError(t, err)
	require.NotContains(t, stored.ChannelInfo.KeyProxyRoutes, first)
	require.Error(t, save(1, second, "direct"))
	require.Equal(t, "socks5h://relay.example:1234", stored.SettingForKey("second").Proxy)
	require.Equal(t, "http://pool.example:8080", stored.SettingForKey("replacement").Proxy)
	require.NoError(t, save(0, second, ""))
	stored, err = GetChannelById(ch.Id, true)
	require.NoError(t, err)
	require.Equal(t, "http://pool.example:8080", stored.SettingForKey("second").Proxy)
}
