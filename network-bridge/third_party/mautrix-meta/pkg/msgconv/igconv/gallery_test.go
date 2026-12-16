package igconv

import (
	"testing"

	"go.mau.fi/mautrix-meta/pkg/messagix/responses"
)

func TestMediaIDFromShortcode(t *testing.T) {
	for code, want := range map[string]string{"B": "1", "BA": "64", "__": "4095", "B__________": "2305843009213693951", "B__________extra": "2305843009213693951"} {
		if got, ok := MediaIDFromShortcode(code); !ok || got != want {
			t.Fatalf("%s: got %q %v, want %s", code, got, ok, want)
		}
	}
	if _, ok := MediaIDFromShortcode("bad!code"); ok {
		t.Fatal("accepted a character outside the alphabet")
	}
}

func TestGalleryOfKeepsOrderAndMarksShared(t *testing.T) {
	child := func(id string, video bool) *responses.Items {
		it := &responses.Items{ID: id}
		it.ImageVersions2.Candidates = append(it.ImageVersions2.Candidates, responses.Candidates{Width: 1080, Height: 1350, URL: "https://cdn/" + id + ".jpg"})
		if video {
			it.VideoVersions = append(it.VideoVersions, responses.VideoVersions{Width: 720, Height: 1280, URL: "https://cdn/" + id + ".mp4"})
		}
		return it
	}
	post := &responses.Items{CarouselMedia: []*responses.Items{child("1_9", false), child("2_9", true), child("3_9", false)}}
	items := GalleryOf(post, "2")
	if len(items) != 3 {
		t.Fatalf("want 3 items, got %d", len(items))
	}
	if items[0].URL != "https://cdn/1_9.jpg" || items[0].Video || items[0].Shared {
		t.Fatalf("first item wrong: %+v", items[0])
	}
	if !items[1].Video || items[1].URL != "https://cdn/2_9.mp4" || items[1].Poster != "https://cdn/2_9.jpg" || !items[1].Shared {
		t.Fatalf("video item wrong: %+v", items[1])
	}
	if GalleryOf(&responses.Items{CarouselMedia: []*responses.Items{child("1", false)}}, "") != nil {
		t.Fatal("a one-item carousel is no gallery")
	}
}
