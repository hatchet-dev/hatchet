//go:build integration

package repository_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/hatchet-dev/hatchet/internal/testutils"
	"github.com/hatchet-dev/hatchet/pkg/config/database"
	v1 "github.com/hatchet-dev/hatchet/pkg/repository"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
	"github.com/hatchet-dev/hatchet/pkg/timezone"
)

func TestUserPreference(t *testing.T) {
	t.Setenv("SERVER_MSGQUEUE_RABBITMQ_URL", "amqp://user:password@localhost:5672/")

	testutils.RunTestWithDatabase(t, func(conf *database.Layer) error {
		ctx := context.Background()
		users := conf.V1.User()

		hash, err := v1.HashPassword("password-for-tests")
		require.NoError(t, err)

		user, err := users.CreateUser(ctx, &v1.CreateUserOpts{
			Email:    fmt.Sprintf("preferences-%s@example.com", uuid.NewString()),
			Password: hash,
		})
		require.NoError(t, err)

		dark := sqlcv1.V1UserThemeDark
		paris := "Europe/Paris"

		t.Run("a user who never saved preferences gets the defaults", func(t *testing.T) {
			pref, err := users.GetUserPreference(ctx, user.ID)
			require.NoError(t, err)
			assert.Equal(t, user.ID, pref.UserID)
			assert.Equal(t, sqlcv1.V1UserThemeSystem, pref.Theme)
			assert.False(t, pref.Timezone.Valid)
		})

		t.Run("the first saved preference stores the default for the other", func(t *testing.T) {
			pref, err := users.UpdateUserPreference(ctx, user.ID, &v1.UpdateUserPreferenceOpts{Theme: &dark})
			require.NoError(t, err)
			assert.Equal(t, dark, pref.Theme)
			assert.False(t, pref.Timezone.Valid)
		})

		t.Run("setting one preference leaves the other unchanged", func(t *testing.T) {
			pref, err := users.UpdateUserPreference(ctx, user.ID, &v1.UpdateUserPreferenceOpts{Timezone: &paris})
			require.NoError(t, err)
			assert.Equal(t, dark, pref.Theme)
			assert.Equal(t, paris, pref.Timezone.String)

			stored, err := users.GetUserPreference(ctx, user.ID)
			require.NoError(t, err)
			assert.Equal(t, dark, stored.Theme)
			assert.Equal(t, paris, stored.Timezone.String)
		})

		t.Run("system clears the stored time zone", func(t *testing.T) {
			system := timezone.System
			pref, err := users.UpdateUserPreference(ctx, user.ID, &v1.UpdateUserPreferenceOpts{Timezone: &system})
			require.NoError(t, err)
			assert.Equal(t, dark, pref.Theme)
			assert.False(t, pref.Timezone.Valid)
		})

		return nil
	})
}
