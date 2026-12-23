package service

import (
	"github.com/QuantumNous/new-api/common"
	"github.com/stretchr/testify/require"
	"net/http"
	"net/url"
	"testing"
)

func TestExplicitDirectProxySkipsEnvironment(t *testing.T) {
	u, err := common.ParseProxyURLStrict("direct")
	require.NoError(t, err)
	factory, err := newTransportFactory(u, nil)
	require.NoError(t, err)
	require.Nil(t, factory().Proxy)
	require.NoError(t, configureProxyTransport(&http.Transport{}, &url.URL{Scheme: "direct"}))
	normalized, err := NormalizeProxyURL(" direct ")
	require.NoError(t, err)
	require.Equal(t, "direct", normalized)
}
