package store

import (
	"context"
	"errors"
	"slices"
	"strings"
)

// Bounds of ActivityEvents.
const (
	maxActivityEvents = 50_000
	maxActivityBytes  = 8 << 20
)

// ActivityEvents returns a session's events of some types without the long
// texts they carry (a command's output, an answer), oldest first: for counting
// what was done. cut reports that there were too many, and the oldest are
// missing.
func (s *DB) ActivityEvents(ctx context.Context, sessionID string, types ...string) (evs []Event, cut bool, err error) {
	if len(types) == 0 {
		return nil, false, nil
	}
	args := []any{sessionID}
	for _, t := range types {
		args = append(args, t)
	}
	full, loaded := errors.New("full"), 0
	err = eachEventData(ctx, s.db, `json_remove(data_json, '$.output', '$.summary', '$.detail')`,
		`WHERE session_id = ? AND type IN (?`+strings.Repeat(",?", len(types)-1)+`) ORDER BY seq DESC LIMIT ?`, func(e Event) error {
			if loaded += recordOverhead + len(e.DataJSON); len(evs) >= maxActivityEvents || loaded > maxActivityBytes && len(evs) > 0 {
				return full
			}
			evs = append(evs, e)
			return nil
		}, append(args, maxActivityEvents+1)...)
	if cut = errors.Is(err, full); cut {
		err = nil
	}
	slices.Reverse(evs)
	return evs, cut, err
}
