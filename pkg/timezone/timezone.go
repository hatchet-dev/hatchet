// Package timezone lists the IANA time zone names a user can choose.
package timezone

//go:generate go run ./gen

var valid = func() map[string]struct{} {
	m := make(map[string]struct{}, len(names))

	for _, name := range names {
		m[name] = struct{}{}
	}

	return m
}()

// Valid reports whether name is an IANA time zone name a user can choose.
func Valid(name string) bool {
	_, ok := valid[name]
	return ok
}
