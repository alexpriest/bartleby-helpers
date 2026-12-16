// Bartleby's own (2026-12-16, patch 3 in PATCHES.md). AGPL-3.0 like the rest of this tree.

package igconv

import (
	"context"
	"errors"
	"math/big"
	"strings"

	"go.mau.fi/mautrix-meta/pkg/instameow"
	"go.mau.fi/mautrix-meta/pkg/messagix/responses"
)

// GalleryExtraKey carries a shared carousel post's items on the converted part, beside the one
// item the connector downloads. The bridge adapter downloads the rest and records them.
const GalleryExtraKey = "com.bartleby.gallery"

// GalleryItem is one photo or video of a shared carousel post. URL is the best rendition; a
// video's Poster is its best still, so the chat can draw it before anyone plays it.
type GalleryItem struct {
	URL    string `json:"url"`
	Poster string `json:"poster,omitempty"`
	Video  bool   `json:"video,omitempty"`
	Width  int    `json:"width,omitempty"`
	Height int    `json:"height,omitempty"`
	// Shared marks the item the person shared, which the chat shows first.
	Shared bool `json:"shared,omitempty"`
}

// GalleryOf lists a carousel post's items in the post's own order. A post that is not a carousel,
// or has one item, is no gallery: nil.
func GalleryOf(post *responses.Items, sharedChildID string) []GalleryItem {
	if post == nil || len(post.CarouselMedia) < 2 {
		return nil
	}
	items := make([]GalleryItem, 0, len(post.CarouselMedia))
	for _, child := range post.CarouselMedia {
		if child == nil {
			continue
		}
		var item GalleryItem
		for _, video := range child.VideoVersions {
			if video.Width*video.Height > item.Width*item.Height {
				item.URL, item.Width, item.Height, item.Video = video.URL, video.Width, video.Height, true
			}
		}
		var still string
		stillArea := 0
		for _, image := range child.ImageVersions2.Candidates {
			if image.Width*image.Height > stillArea {
				still, stillArea = image.URL, image.Width*image.Height
				if !item.Video {
					item.Width, item.Height = image.Width, image.Height
				}
			}
		}
		if item.Video {
			item.Poster = still
		} else {
			item.URL = still
		}
		if item.URL == "" {
			continue
		}
		item.Shared = sharedChildID != "" && strings.Contains(child.ID, sharedChildID)
		items = append(items, item)
	}
	if len(items) < 2 {
		return nil
	}
	return items
}

// ErrNotGallery is what FetchGallery answers for a post with one item.
var ErrNotGallery = errors.New("not a gallery")

// FetchGallery asks Instagram for a post by its shortcode, the part of its address after /p/,
// for a share that arrived before the connector kept galleries.
func FetchGallery(ctx context.Context, cli *instameow.Client, shortcode, sharedChildID string) ([]GalleryItem, error) {
	mediaID, ok := MediaIDFromShortcode(shortcode)
	if !ok {
		return nil, errors.New("not a post shortcode")
	}
	resp, err := cli.FetchMedia(ctx, mediaID, shortcode)
	if err != nil {
		return nil, err
	}
	if len(resp.Items) == 0 {
		return nil, errors.New("no items found in media fetch response")
	}
	items := GalleryOf(resp.Items[0], sharedChildID)
	if items == nil {
		return nil, ErrNotGallery
	}
	return items, nil
}

const shortcodeAlphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"

// MediaIDFromShortcode turns a post's shortcode into its numeric media ID: the shortcode is the
// ID written in base 64. A private post's longer shortcode carries the ID in its first 11 places.
func MediaIDFromShortcode(shortcode string) (string, bool) {
	if len(shortcode) > 11 {
		shortcode = shortcode[:11]
	}
	if shortcode == "" {
		return "", false
	}
	n := new(big.Int)
	base := big.NewInt(64)
	for _, r := range shortcode {
		i := strings.IndexRune(shortcodeAlphabet, r)
		if i < 0 {
			return "", false
		}
		n.Mul(n, base)
		n.Add(n, big.NewInt(int64(i)))
	}
	return n.String(), true
}
