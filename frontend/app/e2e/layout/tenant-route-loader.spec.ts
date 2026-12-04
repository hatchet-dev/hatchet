import {
  expect,
  login,
  TAGS,
  tenantBasePath,
  test,
  waitForTenantShell,
} from '../support/fixtures';
import type { Page } from '@playwright/test';

// The tenant route's loader checks membership and loads the tenant. It must
// run when the tenant changes, and not again on every page change within the
// same tenant.
function countTenantBootstrapRequests(page: Page) {
  const counts = { memberships: 0, tenant: 0 };

  page.on('request', (request) => {
    const { pathname } = new URL(request.url());
    if (pathname.endsWith('/api/v1/users/memberships')) {
      counts.memberships += 1;
    }
    if (/^\/api\/v1\/tenants\/[^/]+$/.test(pathname)) {
      counts.tenant += 1;
    }
  });

  return counts;
}

async function clickSidebarLink(page: Page, name: string) {
  const sidebar = page.getByTestId('v1-sidebar');
  await sidebar.getByRole('link', { name, exact: true }).click();
  await expect(page).toHaveURL(new RegExp(`/${name.toLowerCase()}$`));
}

// Client-side navigation, so the router reuses the loaded tenant route
// match instead of starting a fresh page load.
async function navigateInApp(page: Page, path: string) {
  await page.evaluate((to) => {
    window.history.pushState({}, '', to);
    window.dispatchEvent(new PopStateEvent('popstate', { state: {} }));
  }, path);
}

test.describe('tenant route loader', { tag: TAGS.seeded }, () => {
  test.beforeEach(async ({ page }) => {
    await page.setViewportSize({ width: 1280, height: 800 });
    await login(page, 'owner');
    await waitForTenantShell(page);
  });

  test('does not refetch the tenant bootstrap between pages of a tenant', async ({
    page,
  }) => {
    const counts = countTenantBootstrapRequests(page);

    for (const name of ['Runs', 'Events', 'Workers', 'Workflows']) {
      await clickSidebarLink(page, name);
    }

    expect(counts).toEqual({ memberships: 0, tenant: 0 });
  });

  test('re-runs the access check when the tenant changes', async ({ page }) => {
    const validTenantPath = tenantBasePath(page);
    const counts = countTenantBootstrapRequests(page);

    await navigateInApp(
      page,
      '/tenants/11111111-2222-4333-8444-555555555555/runs',
    );
    await expect(page.getByText('Access denied')).toBeVisible();
    expect(counts.memberships).toBeGreaterThan(0);

    await navigateInApp(page, `${validTenantPath}/workers`);
    await expect(page.getByTestId('v1-sidebar')).toBeVisible();
    await expect(page.getByText('Access denied')).toHaveCount(0);
  });
});
