package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
)

// Limits on the pictures attached to one message.
const (
	MaxImages     = 6
	MaxImageBytes = 5 << 20
)

// ErrBadImage is returned for a picture that is of a kind or size Kanbo does not take.
var ErrBadImage = errors.New("bad image")

var imageTypes = map[string]string{"image/png": ".png", "image/jpeg": ".jpg", "image/gif": ".gif", "image/webp": ".webp"}

// Image is a picture attached to a message. Data is only set when it is fetched whole.
type Image struct {
	ID      string `json:"id"`
	EventID string `json:"-"`
	Mime    string `json:"mime"`
	Size    int    `json:"size"`
	Data    []byte `json:"-"`
}

// Ext is the file extension that goes with the picture's type.
func (i Image) Ext() string { return imageTypes[i.Mime] }

// CheckImage decides the type of a picture from its content (never from a name the client gave) and checks its size.
func CheckImage(data []byte) (mime string, err error) {
	if len(data) == 0 || len(data) > MaxImageBytes {
		return "", fmt.Errorf("%w: 画像は1枚%dMB までです", ErrBadImage, MaxImageBytes>>20)
	}
	mime = http.DetectContentType(data)
	if _, ok := imageTypes[mime]; !ok {
		return "", fmt.Errorf("%w: png、jpeg、gif、webp の画像だけ付けられます", ErrBadImage)
	}
	return mime, nil
}

// AddEventImages attaches pictures to an event that was just added. Nothing is stored if any is not acceptable.
func (s *Store) AddEventImages(ctx context.Context, eventID string, pics [][]byte) error {
	if len(pics) > MaxImages {
		return fmt.Errorf("%w: 画像は%d枚までです", ErrBadImage, MaxImages)
	}
	mimes := make([]string, len(pics))
	for i, p := range pics {
		m, err := CheckImage(p)
		if err != nil {
			return err
		}
		mimes[i] = m
	}
	return s.inTx(ctx, func(tx *sql.Tx) error {
		for i, p := range pics {
			if _, err := tx.ExecContext(ctx, `INSERT INTO event_images(id,event_id,mime,size,data,created_at) VALUES(?,?,?,?,?,?)`,
				newID("img"), eventID, mimes[i], len(p), p, nowMS()); err != nil {
				return err
			}
		}
		return nil
	})
}

// GetImage returns one picture with its bytes.
func (s *Store) GetImage(ctx context.Context, id string) (Image, error) {
	var i Image
	err := s.db.QueryRowContext(ctx, `SELECT id,event_id,mime,size,data FROM event_images WHERE id=?`, id).Scan(&i.ID, &i.EventID, &i.Mime, &i.Size, &i.Data)
	if errors.Is(err, sql.ErrNoRows) {
		return i, ErrNotFound
	}
	return i, err
}

// EventImages returns the pictures of the given events, with their bytes, keyed by event.
func (s *Store) EventImages(ctx context.Context, eventIDs ...string) (map[string][]Image, error) {
	out := map[string][]Image{}
	for _, id := range eventIDs {
		rows, err := s.db.QueryContext(ctx, `SELECT id,event_id,mime,size,data FROM event_images WHERE event_id=? ORDER BY created_at, id`, id)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var i Image
			if err := rows.Scan(&i.ID, &i.EventID, &i.Mime, &i.Size, &i.Data); err != nil {
				rows.Close()
				return nil, err
			}
			out[id] = append(out[id], i)
		}
		if err := rows.Err(); err != nil {
			return nil, err
		}
		rows.Close()
	}
	return out, nil
}

// fillImages sets Event.Images (the picture ids) on the events.
func fillImages(ctx context.Context, q querier, evs []Event) error {
	for i := range evs {
		evs[i].Images = []string{}
		rows, err := q.QueryContext(ctx, `SELECT id FROM event_images WHERE event_id=? ORDER BY created_at, id`, evs[i].ID)
		if err != nil {
			return err
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return err
			}
			evs[i].Images = append(evs[i].Images, id)
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return err
		}
	}
	return nil
}
