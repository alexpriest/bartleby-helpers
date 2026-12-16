//go:build bridge_instagram

package main

import (
	"context"
	"errors"
	"fmt"

	"go.mau.fi/mautrix-meta/pkg/igconnector"
	"go.mau.fi/mautrix-meta/pkg/msgconv/igconv"
	"maunium.net/go/mautrix/bridgev2"
)

// Instagram is mautrix-meta's Instagram connector. Pure Go.
func init() {
	registerNetwork(&Network{
		Name:       "instagram",
		LoginFlows: []string{"instagram"},
		New:        func() bridgev2.NetworkConnector { return &igconnector.IGConnector{} },
		Configure: func(cfg map[string]any, s Secrets) {
			setPath(cfg, false, "send_presence_on_typing")
		},
		FetchGallery: instagramGallery,
	})
}

// instagramGallery asks Instagram for a shared post's items: one request, the one the connector
// makes for every share as it arrives.
func instagramGallery(ctx context.Context, client bridgev2.NetworkAPI, postURL string) ([]GalleryRef, error) {
	ig, ok := client.(*igconnector.IGClient)
	if !ok || ig.Client == nil {
		return nil, errors.New("not connected")
	}
	shortcode, child, ok := postShortcode(postURL)
	if !ok {
		return nil, fmt.Errorf("not a post address: %q", postURL)
	}
	items, err := igconv.FetchGallery(ctx, ig.Client, shortcode, child)
	if errors.Is(err, igconv.ErrNotGallery) {
		return nil, errNotGallery
	} else if err != nil {
		return nil, err
	}
	refs := make([]GalleryRef, len(items))
	for i, item := range items {
		refs[i] = GalleryRef(item)
	}
	return refs, nil
}
