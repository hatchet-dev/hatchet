package users

import (
	"errors"

	"github.com/jackc/pgerrcode"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/labstack/echo/v4"

	"github.com/hatchet-dev/hatchet/api/v1/server/oas/apierrors"
	"github.com/hatchet-dev/hatchet/api/v1/server/oas/gen"
	"github.com/hatchet-dev/hatchet/api/v1/server/oas/transformers"
	v1 "github.com/hatchet-dev/hatchet/pkg/repository"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

const timezoneCheckConstraint = "v1_user_preference_timezone_check"

func (u *UserService) UserUpdatePreferences(ctx echo.Context, request gen.UserUpdatePreferencesRequestObject) (gen.UserUpdatePreferencesResponseObject, error) {
	user := ctx.Get("user").(*sqlcv1.User)

	opts := &v1.UpdateUserPreferenceOpts{
		SetTheme:    request.Body.Theme.IsSpecified(),
		SetTimezone: request.Body.Timezone.IsSpecified(),
	}

	if theme, err := request.Body.Theme.Get(); err == nil {
		dbTheme := sqlcv1.V1UserTheme(theme)

		if !dbTheme.Valid() {
			return gen.UserUpdatePreferences400JSONResponse(
				apierrors.NewAPIErrors("theme must be one of light, dark or system"),
			), nil
		}

		opts.Theme = sqlcv1.NullV1UserTheme{V1UserTheme: dbTheme, Valid: true}
	}

	if timezone, err := request.Body.Timezone.Get(); err == nil {
		opts.Timezone = pgtype.Text{String: timezone, Valid: true}
	}

	pref, err := u.config.V1.User().UpdateUserPreference(ctx.Request().Context(), user.ID, opts)

	var pgErr *pgconn.PgError

	if errors.As(err, &pgErr) && pgErr.Code == pgerrcode.CheckViolation && pgErr.ConstraintName == timezoneCheckConstraint {
		return gen.UserUpdatePreferences400JSONResponse(
			apierrors.NewAPIErrors("timezone must be an IANA time zone name, for example Europe/Paris"),
		), nil
	}

	if err != nil {
		return nil, err
	}

	return gen.UserUpdatePreferences200JSONResponse(*transformers.ToUserPreferences(pref)), nil
}
