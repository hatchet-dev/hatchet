package sandboxoperator

import (
	"encoding/json"
	"reflect"
	"testing"
)

func TestEgress(t *testing.T) {
	for _, tc := range []struct {
		in      string
		valid   bool
		cidrs   []string
		domains []string
		str     string
	}{
		{`{"allow":[]}`, true, []string{}, []string{}, "deny-all"},
		{`{"deny":[]}`, true, []string{}, []string{}, "allow-all"},
		{`{"allow":["10.0.0.1","10.1.2.3/16","*.github.com","example.com"]}`, true, []string{"10.0.0.1/32", "10.1.0.0/16"}, []string{"*.github.com", "example.com"}, "allow 10.0.0.1, 10.1.2.3/16, *.github.com, example.com"},
		{`{"deny":["::1"]}`, true, []string{"::1/128"}, []string{}, "deny ::1"},
		{`{"allow":[" Example.COM "]}`, true, []string{}, []string{"example.com"}, "allow example.com"},
		{`{}`, false, nil, nil, ""},
		{`{"allow":[],"deny":[]}`, false, nil, nil, ""},
		{`{"allow":["https://example.com"]}`, false, nil, nil, ""},
		{`{"allow":["example.com:443"]}`, false, nil, nil, ""},
	} {
		var e Egress
		if err := json.Unmarshal([]byte(tc.in), &e); err != nil {
			t.Fatal(err)
		}
		if err := e.validate(); (err == nil) != tc.valid {
			t.Fatalf("%s: validate = %v, want valid %v", tc.in, err, tc.valid)
		}
		if !tc.valid {
			continue
		}
		cidrs, domains := e.Split()
		if !reflect.DeepEqual(cidrs, tc.cidrs) || !reflect.DeepEqual(domains, tc.domains) {
			t.Fatalf("%s: split = %v %v, want %v %v", tc.in, cidrs, domains, tc.cidrs, tc.domains)
		}
		if e.String() != tc.str {
			t.Fatalf("%s: string = %q, want %q", tc.in, e.String(), tc.str)
		}
		round, _ := json.Marshal(&e)
		var back Egress
		_ = json.Unmarshal(round, &back)
		if back.DenyAll() != e.DenyAll() || back.AllowAll() != e.AllowAll() || (back.Allow == nil) != (e.Allow == nil) {
			t.Fatalf("%s: mode lost over a JSON round trip: %s", tc.in, round)
		}
	}
}

func TestEgressWithHost(t *testing.T) {
	for _, tc := range []struct {
		in   *Egress
		addr string
		want *Egress
	}{
		{nil, "engine.example.com:443", nil},
		{&Egress{Deny: []string{"10.0.0.1"}}, "engine.example.com:443", &Egress{Deny: []string{"10.0.0.1"}}},
		{&Egress{Allow: []string{}}, "Engine.Example.com:443", &Egress{Allow: []string{"engine.example.com"}}},
		{&Egress{Allow: []string{"example.com"}}, "10.0.0.5:7070", &Egress{Allow: []string{"example.com", "10.0.0.5"}}},
		{&Egress{Allow: []string{"engine.example.com"}}, "engine.example.com:443", &Egress{Allow: []string{"engine.example.com"}}},
		{&Egress{Allow: []string{}}, "[::1]:7070", &Egress{Allow: []string{"::1"}}},
		{&Egress{Allow: []string{}}, "engine.example.com", &Egress{Allow: []string{"engine.example.com"}}},
	} {
		if got := tc.in.withHost(tc.addr); !reflect.DeepEqual(got, tc.want) {
			t.Fatalf("%v withHost(%q) = %v, want %v", tc.in, tc.addr, got, tc.want)
		}
	}
}
