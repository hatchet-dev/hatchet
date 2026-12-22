package shardpair

import (
	"time"

	"github.com/google/uuid"

	"github.com/hatchet-dev/hatchet/pkg/enums"
)

// MaxSnapshotRows is the most users, tenants, or members one import accepts.
const MaxSnapshotRows = 10000

// User is one user row. Soft-deleted users stay in the snapshot.
type User struct {
	ID        uuid.UUID  `json:"id"`
	Email     string     `json:"email"`
	Name      *string    `json:"name"`
	CreatedAt time.Time  `json:"created_at"`
	UpdatedAt time.Time  `json:"updated_at"`
	DeletedAt *time.Time `json:"deleted_at"`
}

// Tenant is one tenant row. Organization membership is control-plane state and
// is not in the snapshot.
type Tenant struct {
	ID        uuid.UUID  `json:"id"`
	Name      string     `json:"name"`
	Slug      string     `json:"slug"`
	CreatedAt time.Time  `json:"created_at"`
	UpdatedAt time.Time  `json:"updated_at"`
	DeletedAt *time.Time `json:"deleted_at"`
}

// Member is one tenant membership. Members have no soft-delete column.
type Member struct {
	ID              uuid.UUID              `json:"id"`
	TenantID        uuid.UUID              `json:"tenant_id"`
	UserID          uuid.UUID              `json:"user_id"`
	Role            enums.TenantMemberRole `json:"role"`
	CanViewPayloads bool                   `json:"can_view_payloads"`
	CreatedAt       time.Time              `json:"created_at"`
	UpdatedAt       time.Time              `json:"updated_at"`
}

// Snapshot contains the identity fields shared during enrollment. Field order
// and JSON tags are part of the signed message. Credentials and verification
// flags stay local.
type Snapshot struct {
	Users   []User   `json:"users"`
	Tenants []Tenant `json:"tenants"`
	Members []Member `json:"members"`
}
