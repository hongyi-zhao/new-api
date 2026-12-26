package service

import (
	"context"

	"github.com/QuantumNous/new-api/model"
)

// listCodexModels reads one OAuth account's model list. Hidden Codex models
// (auto-review and legacy sessions) remain callable without being advertised.
func listCodexModels(ctx context.Context, ch *model.Channel, rawKey string) (int, []LiveModel, error) {
	key, err := parseCodexOAuthKey(rawKey)
	if err != nil {
		return 0, nil, err
	}
	baseURL, client, version, err := codexCatalogClient(ctx, ch)
	if err != nil {
		return 0, nil, err
	}
	// Existing credential refresh owns any OAuth renewal. Discovery is read-only.
	status, items, err := fetchCodexCatalog(ctx, client, baseURL, key, version, ch)
	models := make([]LiveModel, 0, len(items))
	for _, item := range items {
		models = append(models, LiveModel{ID: item.Slug, Listed: item.Visibility == "" || item.Visibility == "list"})
	}
	return status, models, err
}
