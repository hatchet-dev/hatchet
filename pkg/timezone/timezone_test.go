package timezone

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestValid(t *testing.T) {
	for _, name := range []string{"Europe/Paris", "America/Argentina/Buenos_Aires", "UTC", "Etc/UTC", "Asia/Kolkata", "Asia/Calcutta"} {
		assert.True(t, Valid(name), name)
	}

	for _, name := range []string{"", "Factory", "Local", "localtime", "posixrules", "europe/paris", "foo+3", "UTC+3", "Europe/Paris "} {
		assert.False(t, Valid(name), name)
	}
}
