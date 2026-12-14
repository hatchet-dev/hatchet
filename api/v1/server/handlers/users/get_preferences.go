package users

import (
	"github.com/labstack/echo/v4"

	"github.com/hatchet-dev/hatchet/api/v1/server/oas/gen"
	"github.com/hatchet-dev/hatchet/api/v1/server/oas/transformers"
	"github.com/hatchet-dev/hatchet/pkg/repository/sqlcv1"
)

func (u *UserService) UserGetPreferences(ctx echo.Context, request gen.UserGetPreferencesRequestObject) (gen.UserGetPreferencesResponseObject, error) {
	user := ctx.Get("user").(*sqlcv1.User)

	pref, err := u.config.V1.User().GetUserPreference(ctx.Request().Context(), user.ID)

	if err != nil {
		return nil, err
	}

	return gen.UserGetPreferences200JSONResponse(*transformers.ToUserPreferences(pref)), nil
}
