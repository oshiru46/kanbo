package store

import (
	"context"
	"errors"
	"testing"
)

var tinyPNG = []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR\x00\x00\x00\x01\x00\x00\x00\x01\x08\x06\x00\x00\x00\x1f\x15\xc4\x89")

func TestCheckImage(t *testing.T) {
	if m, err := CheckImage(tinyPNG); err != nil || m != "image/png" {
		t.Fatalf("png: %q %v", m, err)
	}
	for name, b := range map[string][]byte{"text": []byte("<script>alert(1)</script>"), "svg": []byte("<svg xmlns='http://www.w3.org/2000/svg'/>"), "empty": nil, "big": make([]byte, MaxImageBytes+1)} {
		if _, err := CheckImage(b); !errors.Is(err, ErrBadImage) {
			t.Errorf("%s accepted: %v", name, err)
		}
	}
}

func TestEventImages(t *testing.T) {
	s, err := Open(t.TempDir() + "/k.db")
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	ctx := context.Background()
	ev, _, err := s.AddEvent(ctx, "", "手動", "自分", "ここがおかしい", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.AddEventImages(ctx, ev.ID, [][]byte{tinyPNG, []byte("nope")}); !errors.Is(err, ErrBadImage) {
		t.Fatalf("bad image stored: %v", err)
	}
	if err := s.AddEventImages(ctx, ev.ID, [][]byte{tinyPNG}); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetEvent(ctx, ev.ID)
	if err != nil || len(got.Images) != 1 {
		t.Fatalf("event images: %v %v", got.Images, err)
	}
	img, err := s.GetImage(ctx, got.Images[0])
	if err != nil || img.Mime != "image/png" || string(img.Data) != string(tinyPNG) {
		t.Fatalf("image: %+v %v", img, err)
	}
	list, _ := s.ListEvents(ctx, 10)
	if len(list) != 1 || len(list[0].Images) != 1 {
		t.Fatalf("list: %+v", list)
	}
}
