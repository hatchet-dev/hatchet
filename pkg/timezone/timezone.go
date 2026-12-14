// Package timezone lists the IANA time zone names a user can choose.
package timezone

import (
	"slices"
)

//go:generate go run ./gen

var valid = func() map[string]struct{} {
	m := make(map[string]struct{}, len(names))

	for _, name := range names {
		m[name] = struct{}{}
	}

	return m
}()

func Names() []string {
	return slices.Clone(names)
}

func Valid(name string) bool {
	_, ok := valid[name]
	return ok
}
