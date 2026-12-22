//go:build !e2e && !load && !rampup && !integration

package repository

// Helpers for the tests in package repository_test. A test that imports a package which itself
// imports this one (pkg/repository/v2) has to live there, or the test binary has an import cycle.
var (
	SetupPostgresWithMigration = setupPostgresWithMigration
	CreateLimitTestTenant      = createLimitTestTenant
	CreateTestUser             = createTestUser
	TestContext                = ctx
)
