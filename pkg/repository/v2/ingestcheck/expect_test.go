//go:build !e2e && !load && !rampup && !integration

package ingestcheck

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// The scenarios state the state they expect: a topic's events, in order, with the header fields
// that matter, and the view rows with the columns that matter. A field or column a scenario does
// not list is not checked.
//
// Expected values are Go values compared with the actual ones as JSON: 3 matches the number 3 and
// not the string "3", a uuid.UUID matches its string. A map lists the fields an object must carry;
// anything else must be equal. A view row is read as to_jsonb(row), so an array column is a JSON
// array and a jsonb column its JSON value.

// ev is an expected event: its kind and the header fields it must carry.
type ev struct {
	kind   string
	header map[string]any
}

// row is an expected view row: column name to value.
type row map[string]any

// sentinel stands for a kind of value rather than one value.
type sentinel string

const (
	// null: the column is NULL, or the header field is absent or null
	null sentinel = "NULL"
	// set: anything but that
	set sentinel = "set"
)

// expectLog checks a topic's events against want, kind by kind and then field by field, and
// returns them so later expectations can name an event by its position. A topic whose kinds differ
// stops the test: the expectations after it name events by position.
func expectLog(ctx context.Context, t *testing.T, pool *pgxpool.Pool, tenantID, topic uuid.UUID, what string, want ...ev) []event {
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

	if !slices.Equal(kinds, wantKinds) {
		t.Fatalf("%s %s: the log has %s, want %v", what, topic, describe(got), wantKinds)
	}

	for i, w := range want {
		f, err := fields(got[i])
		noErr(t, err)

		if diff := match(map[string]any(w.header), f, "header"); diff != "" {
			t.Errorf("%s %s: event %s: %s", what, topic, got[i], diff)
		}
	}

	return got
}

// expectRow checks the one row of table that where selects against want; want nil expects no row.
func expectRow(ctx context.Context, t *testing.T, pool *pgxpool.Pool, table, where string, want row, args ...any) {
	t.Helper()

	what := fmt.Sprintf("%s where %s %v", table, where, args)

	rows, err := pool.Query(ctx, fmt.Sprintf(`SELECT to_jsonb(r)::text FROM %s r WHERE %s`, table, where), args...)
	noErr(t, err)

	found, err := pgx.CollectRows(rows, pgx.RowTo[string])
	noErr(t, err)

	switch {
	case want == nil && len(found) > 0:
		t.Errorf("%s: %d rows, want none: %s", what, len(found), found[0])
		return
	case want == nil:
		return
	case len(found) == 0:
		t.Errorf("%s: no row, want %v", what, show(map[string]any(want)))
		return
	case len(found) > 1:
		t.Fatalf("%s: %d rows, want one", what, len(found))
	}

	actual, err := decodeJSON([]byte(found[0]))
	noErr(t, err)

	columns := actual.(map[string]any)

	for name := range want {
		if _, ok := columns[name]; !ok {
			t.Fatalf("%s: no column %s", what, name)
		}
	}

	if diff := match(map[string]any(want), columns, "row"); diff != "" {
		t.Errorf("%s: %s", what, diff)
	}
}

// match compares an expected value with one decoded from JSON and describes the differences.
func match(want, got any, path string) string {
	switch w := want.(type) {
	case sentinel:
		if (got == nil) != (w == null) {
			return fmt.Sprintf("%s is %s, want %s", path, show(got), w)
		}

		return ""
	case map[string]any:
		obj, ok := got.(map[string]any)

		if !ok {
			return fmt.Sprintf("%s is %s, want an object with %s", path, show(got), show(w))
		}

		names := make([]string, 0, len(w))

		for name := range w {
			names = append(names, name)
		}

		sort.Strings(names)

		var diffs []string

		for _, name := range names {
			if diff := match(w[name], obj[name], path+"."+name); diff != "" {
				diffs = append(diffs, diff)
			}
		}

		return strings.Join(diffs, "; ")
	}

	if show(want) != show(got) {
		return fmt.Sprintf("%s is %s, want %s", path, show(got), show(want))
	}

	return ""
}

// show is a value as canonical JSON: object keys sorted, numbers as written.
func show(v any) string {
	if v == nil {
		return "NULL"
	}

	b, err := json.Marshal(v)

	if err != nil {
		return fmt.Sprintf("<%v: %v>", v, err)
	}

	d, err := decodeJSON(b)

	if err != nil {
		return string(b)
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
