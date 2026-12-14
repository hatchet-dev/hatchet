package users

import (
	"github.com/labstack/echo/v4"

	"github.com/hatchet-dev/hatchet/api/v1/server/oas/gen"
	"github.com/hatchet-dev/hatchet/pkg/timezone"
)

func (u *UserService) UserListTimezones(ctx echo.Context, request gen.UserListTimezonesRequestObject) (gen.UserListTimezonesResponseObject, error) {
	return gen.UserListTimezones200JSONResponse{Timezones: timezone.Names()}, nil
}
