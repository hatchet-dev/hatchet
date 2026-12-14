//go:build integration

package repository_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/hatchet-dev/hatchet/internal/testutils"
	"github.com/hatchet-dev/hatchet/pkg/config/database"
	v1 "github.com/hatchet-dev/hatchet/pkg/repository"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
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

		dark := sqlcv1.NullV1UserTheme{V1UserTheme: sqlcv1.V1UserThemeDark, Valid: true}
		paris := pgtype.Text{String: "Europe/Paris", Valid: true}

		t.Run("a user who never saved preferences has none set", func(t *testing.T) {
			pref, err := users.GetUserPreference(ctx, user.ID)
			require.NoError(t, err)
			assert.Equal(t, user.ID, pref.UserID)
			assert.False(t, pref.Theme.Valid)
			assert.False(t, pref.Timezone.Valid)
		})

		t.Run("setting one preference leaves the other unchanged", func(t *testing.T) {
			_, err := users.UpdateUserPreference(ctx, user.ID, &v1.UpdateUserPreferenceOpts{SetTheme: true, Theme: dark})
			require.NoError(t, err)

			pref, err := users.UpdateUserPreference(ctx, user.ID, &v1.UpdateUserPreferenceOpts{SetTimezone: true, Timezone: paris})
			require.NoError(t, err)
			assert.Equal(t, dark, pref.Theme)
			assert.Equal(t, paris, pref.Timezone)

			stored, err := users.GetUserPreference(ctx, user.ID)
			require.NoError(t, err)
			assert.Equal(t, dark, stored.Theme)
			assert.Equal(t, paris, stored.Timezone)
		})

		t.Run("writing a null value unsets the preference", func(t *testing.T) {
			pref, err := users.UpdateUserPreference(ctx, user.ID, &v1.UpdateUserPreferenceOpts{SetTimezone: true})
			require.NoError(t, err)
			assert.False(t, pref.Timezone.Valid)
			assert.Equal(t, dark, pref.Theme)
		})

		t.Run("a time zone that is not an IANA name violates the check constraint", func(t *testing.T) {
			for _, timezone := range []string{"foo+3", "europe/paris", "UTC+3", ""} {
				_, err := users.UpdateUserPreference(ctx, user.ID, &v1.UpdateUserPreferenceOpts{
					SetTimezone: true,
					Timezone:    pgtype.Text{String: timezone, Valid: true},
				})

				var pgErr *pgconn.PgError
				require.True(t, errors.As(err, &pgErr), "timezone %q", timezone)
				assert.Equal(t, pgerrcode.CheckViolation, pgErr.Code)
				assert.Equal(t, "v1_user_preference_timezone_check", pgErr.ConstraintName)
			}
		})

		return nil
	})
}
