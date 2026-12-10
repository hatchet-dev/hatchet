//go:build !e2e && !load && !rampup && !integration

package ingestcheck

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// The scenarios state the state they expect: a topic's events, in order, with the header fields
// that matter, and the view rows with the columns that matter. A field or column a scenario does
// not list is not checked.

// ev is an expected event: its kind and the header fields it must carry. A nested object in
// header lists the fields it must carry in turn.
type ev struct {
	kind   string
	header map[string]any
}

// row is an expected view row: column name to value. Values are written as Postgres prints them,
// JSON as JSON; null and set stand for NULL and for any value that is not NULL.
type row map[string]string

const (
	null = "<NULL>"
	set  = "<set>"
)

// id is how a row names an event: its id.
func id(e event) string {
	return strconv.FormatInt(e.ID, 10)
}

// expectLog checks a topic's events against want, kind by kind and then field by field, and
// returns them so later expectations can name an event by its position. A topic whose kinds differ
// stops the test: the expectations after it name events by position.
func expectLog(ctx context.Context, t *testing.T, tenantID, topic uuid.UUID, what string, want ...ev) []event {
	t.Helper()

	events, err := readEvents(ctx, pool, tenantID)
	noErr(t, err)

	var got []event

	for _, e := range events {
		if e.TopicID == topic {
			got = append(got, e)
		}
	}

	kinds := make([]string, len(got))

	for i, e := range got {
		kinds[i] = kindName(e.Kind)
	}

	wantKinds := make([]string, len(want))

	for i, w := range want {
		wantKinds[i] = w.kind
	}

	if fmt.Sprint(kinds) != fmt.Sprint(wantKinds) {
		t.Fatalf("%s %s: the log has %s, want %v", what, topic, describe(got), wantKinds)
	}

	for i, w := range want {
		f, err := fields(got[i])
		noErr(t, err)

		for name, value := range w.header {
			if diff := match(value, f[name], name); diff != "" {
				t.Errorf("%s %s: event %s %s", what, topic, got[i], diff)
			}
		}
	}

	return got
}

// expectRow checks the one row of table that where selects against want; want nil expects no row.
func expectRow(ctx context.Context, t *testing.T, table, where string, want row, args ...any) {
	t.Helper()

	what := fmt.Sprintf("%s where %s %v", table, where, args)

	rows, err := pool.Query(ctx, fmt.Sprintf(`SELECT to_jsonb(r)::text FROM %s r WHERE %s`, table, where), args...)
	noErr(t, err)

	found, err := pgx.CollectRows(rows, pgx.RowTo[string])
	noErr(t, err)

	switch {
	case len(found) > 1:
		t.Fatalf("%s: %d rows, want one", what, len(found))
	case len(found) == 0 && want != nil:
		t.Errorf("%s: no row, want %v", what, want)
		return
	case len(found) == 1 && want == nil:
		t.Errorf("%s: a row, want none: %s", what, found[0])
		return
	case want == nil:
		return
	}

	actual, err := decodeJSON([]byte(found[0]))
	noErr(t, err)

	columns := actual.(map[string]any)

	for name, value := range want {
		v, ok := columns[name]

		if !ok {
			t.Fatalf("%s: no column %s", what, name)
		}

		var w any = value

		if value != null && value != set && (strings.HasPrefix(value, "{") || strings.HasPrefix(value, "[")) {
			w, err = decodeJSON([]byte(value))
			noErr(t, err)
		}

		if diff := match(w, v, name); diff != "" {
			t.Errorf("%s: %s", what, diff)
		}
	}
}

// match compares an expected value with one decoded from JSON. A map lists the fields the actual
// object must carry; anything else must equal the actual value once both are JSON.
func match(want, got any, path string) string {
	switch w := want.(type) {
	case string:
		switch w {
		case null:
			if got != nil {
				return fmt.Sprintf("%s is %s, want NULL", path, show(got))
			}

			return ""
		case set:
			if got == nil {
				return fmt.Sprintf("%s is NULL, want it set", path)
			}

			return ""
		}
	case map[string]any:
		obj, ok := got.(map[string]any)

		if !ok {
			return fmt.Sprintf("%s is %s, want an object with %v", path, show(got), show(w))
		}

		var diffs []string

		for name, value := range w {
			if diff := match(value, obj[name], path+"."+name); diff != "" {
				diffs = append(diffs, diff)
			}
		}

		return strings.Join(diffs, "; ")
	}

	if got == nil {
		return fmt.Sprintf("%s is missing, want %s", path, show(want))
	}

	if show(want) != show(got) {
		return fmt.Sprintf("%s is %s, want %s", path, show(got), show(want))
	}

	return ""
}

// show is a value as JSON, with a string shown bare so that a column and its expected text compare
// equal.
func show(v any) string {
	if s, ok := v.(string); ok {
		return s
	}

	b, err := json.Marshal(v)

	if err != nil {
		return fmt.Sprint(v)
	}

	// once more through decodeJSON: object keys sorted, numbers as written
	d, err := decodeJSON(b)

	if err != nil {
		return string(b)
	}

	if s, ok := d.(string); ok {
		return s
	}

	b, _ = json.Marshal(d)

	return string(b)
}

func decodeJSON(b []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()

	var v any

	if err := dec.Decode(&v); err != nil {
		return nil, err
	}

	if dec.More() {
		return nil, errors.New("trailing data after the JSON value")
	}

	return v, nil
}
