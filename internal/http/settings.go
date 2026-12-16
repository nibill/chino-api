package http

import (
	"bytes"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"slices"

	"github.com/zaentrum/chino-api/internal/auth"
	"github.com/zaentrum/chino-api/internal/store"
)

// The settings an account keeps on the server, the same on every device it
// signs in on, in one store: GET and PATCH /api/v1/me/settings, by the
// person's subject, deleted with the rest of their data (DELETE /api/v1/me).
// It answers the fields it keeps: watchlist_by_kind, whether every list shows
// its movies and its shows apart (the lists by kind, watchlists.go), and
// home_rows_hidden, the ids of the home rows the person switched off (change
// 16.C28; store.HomeRows names the ids).
//
// A PATCH sets each field its body names. A field the store does not keep,
// or a value a field does not take, refuses the request in the form of
// ADR-0023, part 4 (codeAnswer), and the request changes nothing: the fields
// beside the refused one neither.

// maxSettingsBody bounds what a PATCH of the settings reads: a longer body
// is refused.
const maxSettingsBody = 4096

// settingsJSON is the settings as the store answers them.
type settingsJSON struct {
	WatchlistByKind bool     `json:"watchlist_by_kind"`
	HomeRowsHidden  []string `json:"home_rows_hidden"`
}

func toSettingsJSON(s store.Settings) settingsJSON {
	hidden := s.HomeRowsHidden
	if hidden == nil {
		hidden = []string{}
	}
	return settingsJSON{WatchlistByKind: s.WatchlistByKind, HomeRowsHidden: hidden}
}

// codeAnswer is a refusal in the form of ADR-0023, part 4: the case's code,
// which an app has its own sentence for; the values that sentence needs,
// numbers and names; and a line of English for the log and an app's
// details, never shown as the message.
type codeAnswer struct {
	Error  string         `json:"error"`
	Values map[string]any `json:"values,omitempty"`
	Detail string         `json:"detail"`
}

// getSettings -> GET /me/settings.
func getSettings(st *store.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		userID, _ := auth.SubjectFromContext(r.Context())
		if userID == "" {
			http.Error(w, "no subject", http.StatusUnauthorized)
			return
		}
		s, err := st.GetSettings(r.Context(), userID)
		if err != nil {
			storeFailed(w, r, err)
			return
		}
		writeJSON(w, http.StatusOK, toSettingsJSON(s))
	}
}

// patchSettings -> PATCH /me/settings {"watchlist_by_kind": true|false|null,
// "home_rows_hidden": {"add": [row ids], "remove": [row ids]}}.
// 200 with the settings as kept. Without a database, where nothing is kept,
// a change the store takes is answered as creating, renaming or deleting a
// list is then (listError of store.ErrListNotFound).
func patchSettings(st *store.Store) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		userID, _ := auth.SubjectFromContext(r.Context())
		if userID == "" {
			http.Error(w, "no subject", http.StatusUnauthorized)
			return
		}
		defer r.Body.Close()
		// A body past maxSettingsBody fails to read, and is no JSON object.
		body, ok := jsonObject(http.MaxBytesReader(w, r.Body, maxSettingsBody))
		if !ok {
			// A body that is no JSON object, answered as the lists' routes
			// answer one.
			http.Error(w, "bad json", http.StatusBadRequest)
			return
		}
		change, refused := settingsChange(body)
		if refused != nil {
			writeJSON(w, http.StatusBadRequest, refused)
			return
		}
		if st == nil {
			listError(w, r, store.ErrListNotFound)
			return
		}
		s, err := st.ChangeSettings(r.Context(), userID, change)
		if err != nil {
			storeFailed(w, r, err)
			return
		}
		writeJSON(w, http.StatusOK, toSettingsJSON(s))
	}
}

// jsonObject is the fields of the one JSON object body holds, by name; false
// for a body that holds anything else, a field named twice, or more after the
// object than white space.
func jsonObject(body io.Reader) (map[string]json.RawMessage, bool) {
	dec := json.NewDecoder(body)
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return nil, false
	}
	fields := map[string]json.RawMessage{}
	for dec.More() {
		t, err := dec.Token()
		name, isName := t.(string)
		if err != nil || !isName {
			return nil, false
		}
		if _, twice := fields[name]; twice {
			return nil, false
		}
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return nil, false
		}
		fields[name] = value
	}
	if t, err := dec.Token(); err != nil || t != json.Delim('}') {
		return nil, false
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, false
	}
	return fields, true
}

// settingsChange is what body changes; or, where the store refuses a field
// of it, the refusal of the first such field in the order of their names.
// Every field is checked before anything is written.
func settingsChange(body map[string]json.RawMessage) (store.SettingsChange, *codeAnswer) {
	var change store.SettingsChange
	for _, name := range slices.Sorted(maps.Keys(body)) {
		switch name {
		case "watchlist_by_kind":
			var on *bool
			if err := json.Unmarshal(body[name], &on); err != nil {
				return store.SettingsChange{}, &codeAnswer{Error: "watchlist_by_kind_invalid",
					Detail: "watchlist_by_kind takes true, false or null"}
			}
			// null puts it back to its first value, false.
			v := on != nil && *on
			change.WatchlistByKind = &v
		case "home_rows_hidden":
			rows, ok := homeRowsChange(body[name])
			if !ok {
				return store.SettingsChange{}, &codeAnswer{Error: "home_rows_hidden_invalid",
					Detail: `home_rows_hidden takes {"add": [home row ids], "remove": [home row ids]}`}
			}
			change.HomeRows = &rows
		default:
			return store.SettingsChange{}, &codeAnswer{Error: "setting_unknown",
				Values: map[string]any{"name": name}, Detail: "the settings store keeps no such field"}
		}
	}
	return change, nil
}

// homeRowsChange is the change raw holds: an object of "add", the rows the
// device switched off, and "remove", the rows it switched on again, each a
// list of ids of store.HomeRows (either may be left out; an id twice in one
// list counts once). False for any other shape, a plain list and null among
// them, an id that is no row, and an id in both lists, which says two things
// of one row.
func homeRowsChange(raw json.RawMessage) (store.HomeRowsChange, bool) {
	var fields map[string]json.RawMessage
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) || json.Unmarshal(raw, &fields) != nil || fields == nil {
		return store.HomeRowsChange{}, false
	}
	var out store.HomeRowsChange
	for name, value := range fields {
		var ids []string
		if bytes.Equal(bytes.TrimSpace(value), []byte("null")) || json.Unmarshal(value, &ids) != nil {
			return store.HomeRowsChange{}, false
		}
		for _, id := range ids {
			if !slices.Contains(store.HomeRows, id) {
				return store.HomeRowsChange{}, false
			}
		}
		switch name {
		case "add":
			out.Add = ids
		case "remove":
			out.Remove = ids
		default:
			return store.HomeRowsChange{}, false
		}
	}
	for _, id := range out.Add {
		if slices.Contains(out.Remove, id) {
			return store.HomeRowsChange{}, false
		}
	}
	return out, true
}
