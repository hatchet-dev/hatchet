import { NewTenantSaverForm } from '@/components/forms/new-tenant-saver-form';
import { AppLayout } from '@/components/layout/app-layout';
import { AuthDisabledBanner } from '@/components/layout/auth-disabled-banner';
import { setupCardDialogClassName } from '@/components/layout/setup-card';
import { CreateTenantInviteModal } from '@/components/modals/create-tenant-invite-modal';
import { InviteModal } from '@/components/modals/invite-modal';
import { MembershipClaims } from '@/components/modals/membership-claims';
import { OrganizationInviteMemberModal } from '@/components/modals/organization-invite-member-modal';
import { WelcomeModal } from '@/components/modals/welcome-modal';
import { freePlanLimitNoticeKey } from '@/components/modals/welcome-modal-state';
import SupportChat from '@/components/support-chat';
import TopNav from '@/components/v1/nav/top-nav.tsx';
import { Dialog, DialogContent, DialogTitle } from '@/components/v1/ui/dialog';
import { Loading } from '@/components/v1/ui/loading.tsx';
import { useAnalytics } from '@/hooks/use-analytics';
import useControlPlane from '@/hooks/use-control-plane';
import { useCurrentUser } from '@/hooks/use-current-user.ts';
import {
  pendingInvitesQuery,
  usePendingInvites,
} from '@/hooks/use-pending-invites.ts';
import { useTenantDetails } from '@/hooks/use-tenant';
import api, { queries } from '@/lib/api';
import {
  CONTROL_PLANE_TENANT_STORAGE_KEY,
  fetchControlPlaneStatus,
} from '@/lib/api/api';
import { SubscriptionPlanCode } from '@/lib/api/generated/control-plane/data-contracts';
import { useOrganizationApi } from '@/lib/api/organization-wrapper';
import { useUserApi } from '@/lib/api/user-wrapper';
import { ycRedemptionQuery } from '@/lib/api/yc';
import { lastTenantAtom } from '@/lib/atoms';
import { globalEmitter } from '@/lib/global-emitter';
import { useContextFromParent } from '@/lib/outlet';
import { REDIRECT_TARGET_KEY, reloadToLogin } from '@/lib/redirect';
import { getResourceLimitStatus } from '@/lib/resource-limit-status';
import { OutletWithContext } from '@/lib/router-helpers';
import { cn } from '@/lib/utils';
import { clearYCDealPending, shouldResumeYCDeal } from '@/lib/yc-pending';
import useApiMeta from '@/pages/auth/hooks/use-api-meta';
import { useInactivityDetection } from '@/pages/auth/hooks/use-inactivity-detection';
import { OnboardingModal } from '@/pages/main/v1/overview/components/onboarding-modal';
import type {
  SetupPath,
  StepKey,
} from '@/pages/main/v1/overview/components/onboarding-steps';
import { useUserUniverse } from '@/providers/user-universe';
import queryClient from '@/query-client';
import { appRoutes, tenantOnboardingRoute } from '@/router';
import { useMutation, useQuery } from '@tanstack/react-query';
import {
  redirect,
  useLoaderData,
  useLocation,
  useMatch,
  useMatchRoute,
  useNavigate,
} from '@tanstack/react-router';
import { isAxiosError } from 'axios';
import { useAtom } from 'jotai';
import { lazy, Suspense, useCallback, useEffect, useState } from 'react';

const DevtoolsFooter = import.meta.env.DEV
  ? lazy(() => import('../devtools.tsx'))
  : null;

export async function loader(_args: { request: Request }) {
  const { isControlPlaneEnabled } = await fetchControlPlaneStatus();

  await queryClient.fetchQuery(pendingInvitesQuery(isControlPlaneEnabled));

  // A YC deal survives signing out and back in through its own cookie. Entering
  // the app at the root with one still unapplied resumes that onboarding, which
  // is what makes "sign in with another account and apply it there" work.
  if (
    isControlPlaneEnabled &&
    shouldResumeYCDeal(new URL(window.location.href).pathname)
  ) {
    // A failed lookup is not proof that the deal is gone, so the marker stays
    // and the next entry tries again; only a successful answer clears it.
    const onboarding = await queryClient
      .fetchQuery(ycRedemptionQuery)
      .then((result) => ({ ok: true as const, result }))
      .catch(() => ({ ok: false as const, result: null }));

    if (onboarding.ok) {
      if (
        onboarding.result &&
        onboarding.result.redemption.status !== 'APPLIED'
      ) {
        throw redirect({ to: appRoutes.ycOnboardingRoute.to });
      }

      clearYCDealPending();
    }
  }

  return {
    isControlPlaneEnabled,
  };
}

function AuthenticatedInner() {
  const { tenant, organizationId } = useTenantDetails();
  const { meta } = useApiMeta();
  const { capture } = useAnalytics();
  const {
    currentUser,
    error: userError,
    isLoading: isUserLoading,
  } = useCurrentUser();
  const [lastTenant, setLastTenant] = useAtom(lastTenantAtom);
  const [authBannerDismissed, setAuthBannerDismissed] = useState(() => {
    try {
      return localStorage.getItem('auth-disabled-banner-dismissed') === 'true';
    } catch {
      return false;
    }
  });
  const [newTenantModalOpen, setNewTenantModalOpen] = useState(false);
  const [newTenantUpgradeOpen, setNewTenantUpgradeOpen] = useState(false);
  const [defaultOrganizationId, setDefaultOrganizationId] = useState<
    string | undefined
  >();
  const [newTenantAllTags, setNewTenantAllTags] = useState<string[]>([]);
  const [inviteModalOptions, setInviteModalOptions] = useState<
    | { tenantId?: string; organizationId?: string; defaultEmail?: string }
    | undefined
  >();
  const [orgInviteModal, setOrgInviteModal] = useState<
    { organizationId: string; organizationName: string } | undefined
  >();
  const [showWelcome, setShowWelcome] = useState(false);
  const [inviteModalOpen, setInviteModalOpen] = useState(false);

  const loaderData = useLoaderData({ from: '/' });

  const navigate = useNavigate();

  // The onboarding overlay is open exactly when the tenant onboarding route
  // matches. Keeping that in the URL (rather than component state) makes it
  // survive a refresh, scopes it to the tenant in the path, and gives it
  // working back/forward. The route's search params carry the path and step.
  const onboardingMatch = useMatch({
    from: tenantOnboardingRoute.id,
    shouldThrow: false,
  });
  const onboardingTenant = onboardingMatch?.params.tenant;
  const onboardingOpen = !!onboardingMatch;
  const navigateOnboarding = useCallback(
    ({ path, step }: { path: SetupPath | null; step: StepKey }) => {
      if (onboardingTenant) {
        navigate({
          to: appRoutes.tenantOnboardingRoute.to,
          params: { tenant: onboardingTenant },
          search: { ...(path ? { path } : {}), step },
        });
      }
    },
    [navigate, onboardingTenant],
  );
  const closeOnboarding = useCallback(() => {
    if (onboardingTenant) {
      navigate({
        to: appRoutes.tenantOverviewRoute.to,
        params: { tenant: onboardingTenant },
      });
    }
  }, [navigate, onboardingTenant]);
  const location = useLocation();
  const pathname = location.pathname;
  const matchRoute = useMatchRoute();
  const isAuthPage =
    Boolean(matchRoute({ to: appRoutes.authLoginRoute.to })) ||
    Boolean(matchRoute({ to: appRoutes.authRegisterRoute.to }));
  const isTenantPage = Boolean(
    matchRoute({ to: appRoutes.tenantRoute.to, fuzzy: true }),
  );
  const isOrganizationsPage = Boolean(
    matchRoute({ to: appRoutes.organizationsRoute.to, fuzzy: true }),
  );
  const isTenantsPage = Boolean(matchRoute({ to: appRoutes.tenantsRoute.to }));
  const isCloudEnrollmentPage = Boolean(
    matchRoute({ to: appRoutes.cloudEnrollmentRoute.to }),
  );
  const isOnboardingVerifyEmailPage = Boolean(
    matchRoute({ to: appRoutes.onboardingVerifyRoute.to }),
  );
  const isOnboardingInvitesPage = Boolean(
    matchRoute({ to: appRoutes.onboardingInvitesRoute.to }),
  );
  const isOnboardingCreateTenantPage = Boolean(
    matchRoute({ to: appRoutes.onboardingCreateTenantRoute.to }),
  );
  const isOnboardingCreateOrganizationPage = Boolean(
    matchRoute({ to: appRoutes.onboardingCreateOrganizationRoute.to }),
  );
  const isOnboardingNoTenantsPage = Boolean(
    matchRoute({ to: appRoutes.onboardingNoTenantsRoute.to }),
  );
  const isOnboardingPage =
    isOnboardingVerifyEmailPage ||
    isOnboardingInvitesPage ||
    isOnboardingCreateTenantPage ||
    isOnboardingCreateOrganizationPage ||
    isOnboardingNoTenantsPage;

  const { userUpdateLogoutMutation } = useUserApi();
  const logoutMutation = useMutation({
    ...userUpdateLogoutMutation(),
    onSettled: () => {
      reloadToLogin();
    },
  });

  const { pendingInvitesQuery } = usePendingInvites();

  const {
    isLoaded: isUserUniverseLoaded,
    isFetching: isUserUniverseFetching,
    organizations,
    tenantMemberships,
  } = useUserUniverse();

  const { canBill, isControlPlaneEnabled } = useControlPlane();
  const orgApi = useOrganizationApi();
  const orgIdForTenant = organizations?.find((o) =>
    o.tenants?.some((t) => t.id === tenant?.metadata?.id),
  )?.metadata?.id;
  const orgQuery = useQuery({
    ...orgApi.organizationGetQuery(orgIdForTenant ?? ''),
    enabled: !!orgIdForTenant && isControlPlaneEnabled,
  });
  const inactivityTimeoutMs = isControlPlaneEnabled
    ? ((orgQuery.data as { inactivity_timeout?: number } | undefined)
        ?.inactivity_timeout ?? -1)
    : -1;
  const welcomeBillingState = useQuery({
    ...queries.controlPlane.billing(organizationId || ''),
    enabled: isControlPlaneEnabled && canBill && !!organizationId,
    retry: false,
  });

  useInactivityDetection({
    timeoutMs: inactivityTimeoutMs,
    onInactive: () => {
      logoutMutation.mutate();
    },
  });
  const ctx = useContextFromParent({
    user: currentUser,
    memberships: tenantMemberships,
  });

  useEffect(() => {
    const userErrorStatus = isAxiosError(userError)
      ? userError.status
      : undefined;

    const storeRedirectPath = () => {
      if (
        pathname !== '/' &&
        !pathname.startsWith('/onboarding/') &&
        !pathname.startsWith('/auth/')
      ) {
        // href keeps the search params, which pages such as the CLI login approval carry their request in
        sessionStorage.setItem(REDIRECT_TARGET_KEY, location.href);
      }
    };

    // Skip all redirects for organization/tenants pages
    if (isOrganizationsPage || isTenantsPage) {
      return;
    }

    // If we definitively have no user, always go to login.
    if (!isUserLoading && !currentUser && !isAuthPage) {
      storeRedirectPath();
      navigate({ to: appRoutes.authLoginRoute.to, replace: true });
      return;
    }

    if (userErrorStatus === 401 || userErrorStatus === 403) {
      storeRedirectPath();
      navigate({ to: appRoutes.authLoginRoute.to, replace: true });
      return;
    }

    if (
      currentUser &&
      !currentUser.emailVerified &&
      !isOnboardingVerifyEmailPage
    ) {
      navigate({ to: appRoutes.onboardingVerifyRoute.to, replace: true });
      return;
    }

    // An organization owner can import the organization's first tenant.
    if (isCloudEnrollmentPage && organizations?.some((org) => org.isOwner)) {
      return;
    }

    const pendingInvites = pendingInvitesQuery.isSuccess
      ? pendingInvitesQuery.data
      : null;

    const okayToMakeOnboardingRedirectDecisions =
      pendingInvitesQuery.isSuccess &&
      !isOnboardingPage &&
      isUserUniverseLoaded &&
      !isUserUniverseFetching;

    const shouldHaveAnOrganizationButDoesnt =
      isControlPlaneEnabled &&
      isUserUniverseLoaded &&
      organizations?.length === 0;

    // Redirect to invites page only for users with no memberships yet (new users).
    // Existing users with memberships see the InviteModal overlay instead.
    const mustRedirectToInvitesPage =
      okayToMakeOnboardingRedirectDecisions &&
      (tenantMemberships?.length ?? 0) === 0 &&
      pendingInvites &&
      pendingInvites.inviteCount > 0;

    if (!isOnboardingInvitesPage && mustRedirectToInvitesPage) {
      navigate({ to: appRoutes.onboardingInvitesRoute.to, replace: true });
      return;
    } else if (
      okayToMakeOnboardingRedirectDecisions &&
      shouldHaveAnOrganizationButDoesnt
    ) {
      storeRedirectPath();
      navigate({
        to: appRoutes.onboardingCreateOrganizationRoute.to,
        replace: true,
      });
      return;
    } else if (
      okayToMakeOnboardingRedirectDecisions &&
      isControlPlaneEnabled &&
      organizations &&
      organizations.length > 0 &&
      tenantMemberships.length === 0
    ) {
      storeRedirectPath();
      navigate({
        to: appRoutes.onboardingNoTenantsRoute.to,
        replace: true,
      });
      return;
    } else if (
      okayToMakeOnboardingRedirectDecisions &&
      tenantMemberships.length === 0
    ) {
      storeRedirectPath();
      navigate({
        to: appRoutes.onboardingCreateTenantRoute.to,
        replace: true,
      });
      return;
    }

    // If user has memberships and we're at the bare root, go to their first tenant
    if (pathname === '/' && tenantMemberships && tenantMemberships.length > 0) {
      const savedRedirect = sessionStorage.getItem(REDIRECT_TARGET_KEY);
      if (savedRedirect) {
        sessionStorage.removeItem(REDIRECT_TARGET_KEY);
        navigate({ href: savedRedirect, replace: true });
        return;
      }

      const lastTenantId = lastTenant?.metadata.id;

      const lastTenantInMemberships = lastTenantId
        ? tenantMemberships.find((m) => m.tenant?.metadata.id === lastTenantId)
            ?.tenant
        : undefined;

      // If the cached tenant isn't in the current user's memberships (e.g. user switched),
      // clear it so we don't keep trying to use a stale tenant.
      if (lastTenantId && !lastTenantInMemberships) {
        setLastTenant(undefined);
        if (loaderData.isControlPlaneEnabled) {
          localStorage.removeItem(CONTROL_PLANE_TENANT_STORAGE_KEY);
        }
      }

      const targetTenant =
        lastTenantInMemberships ?? tenantMemberships[0].tenant;

      if (targetTenant) {
        if (loaderData.isControlPlaneEnabled) {
          localStorage.setItem(
            CONTROL_PLANE_TENANT_STORAGE_KEY,
            JSON.stringify(targetTenant),
          );
        }

        // Check if tenant has workflows to decide where to redirect
        api
          .workflowList(targetTenant.metadata.id, { limit: 1 })
          .then((response) => {
            const hasWorkflows =
              response.data.rows && response.data.rows.length > 0;

            navigate({
              to: hasWorkflows
                ? appRoutes.tenantRunsRoute.to
                : appRoutes.tenantOverviewRoute.to,
              params: { tenant: targetTenant.metadata.id },
              replace: true,
            });
          })
          .catch(() => {
            // On error, default to runs page
            navigate({
              to: appRoutes.tenantRunsRoute.to,
              params: { tenant: targetTenant.metadata.id },
              replace: true,
            });
          });
      }
    }
  }, [
    tenant?.metadata.id,
    currentUser,
    pendingInvitesQuery.isSuccess,
    pendingInvitesQuery.data,
    tenantMemberships,
    tenant?.version,
    userError,
    isUserLoading,
    navigate,
    lastTenant,
    pathname,
    location.href,
    isOrganizationsPage,
    isTenantsPage,
    isCloudEnrollmentPage,
    isOnboardingVerifyEmailPage,
    isOnboardingInvitesPage,
    isOnboardingPage,
    isAuthPage,
    setLastTenant,
    isControlPlaneEnabled,
    isUserUniverseLoaded,
    isUserUniverseFetching,
    organizations,
    isOnboardingCreateOrganizationPage,
    isOnboardingCreateTenantPage,
    loaderData.isControlPlaneEnabled,
  ]);

  useEffect(
    () =>
      globalEmitter.on(
        'create-new-tenant',
        ({ defaultOrganizationId, allTenantTags }) => {
          setDefaultOrganizationId(defaultOrganizationId);
          setNewTenantAllTags(allTenantTags ?? []);
          setNewTenantModalOpen(true);
        },
      ),
    [],
  );

  useEffect(
    () =>
      globalEmitter.on('create-tenant-invite', (options) => {
        setInviteModalOptions(options);
      }),
    [],
  );

  useEffect(
    () =>
      globalEmitter.on(
        'create-organization-invite',
        ({ organizationId, organizationName }) => {
          setOrgInviteModal({ organizationId, organizationName });
        },
      ),
    [],
  );

  useEffect(
    () =>
      globalEmitter.on('open-invite-modal', () => {
        setInviteModalOpen(true);
      }),
    [],
  );

  // The free-plan notice is shown once per organization, the first time a
  // free-plan tenant reaches the alarm threshold (or the cap) on any resource
  // limit, rather than right after signup when it is just noise. The query
  // shares its key with the resource-limit notifications, so it adds no request.
  const resourcePolicyQuery = useQuery({
    ...queries.tenantResourcePolicy.get(tenant?.metadata.id ?? ''),
    refetchInterval: 2 * 60_000,
    enabled: isControlPlaneEnabled && canBill && !!tenant?.metadata.id,
  });
  const approachingLimit = (resourcePolicyQuery.data?.limits ?? []).some(
    (limit) => getResourceLimitStatus(limit) !== 'ok',
  );

  useEffect(() => {
    if (!approachingLimit || !organizationId || onboardingOpen) {
      return;
    }

    if (welcomeBillingState.isPending) {
      return;
    }

    const billingStateError = welcomeBillingState.error;
    const billingStateNotFound =
      isAxiosError(billingStateError) &&
      (billingStateError.status === 404 ||
        billingStateError.response?.status === 404);

    if (welcomeBillingState.isError && !billingStateNotFound) {
      return;
    }

    const currentSubscription = billingStateNotFound
      ? undefined
      : welcomeBillingState.data?.currentSubscription;
    const canShowWelcomeForSubscription =
      !currentSubscription ||
      currentSubscription.plan === SubscriptionPlanCode.Free;

    const noticeKey = freePlanLimitNoticeKey(organizationId);
    if (!canShowWelcomeForSubscription || localStorage.getItem(noticeKey)) {
      return;
    }

    localStorage.setItem(noticeKey, new Date().toISOString());
    // oxlint-disable-next-line react/set-state-in-effect -- shown once, alongside the localStorage flag and capture event
    setShowWelcome(true);
    capture('welcome_modal_shown', {
      tenant_id: tenant?.metadata.id,
      source: 'approaching_limit',
    });
  }, [
    tenant?.metadata.id,
    organizationId,
    capture,
    approachingLimit,
    onboardingOpen,
    welcomeBillingState.data?.currentSubscription,
    welcomeBillingState.error,
    welcomeBillingState.isError,
    welcomeBillingState.isPending,
  ]);

  // Auto-open invite modal for users who already have memberships when new invites appear.
  // New users with no memberships are redirected to /onboarding/invites instead.
  // Requires settled data (!isFetching): while a post-accept refetch is in
  // flight the cached inviteCount is stale, and opening on it would resurface
  // an already-processed invite.
  const shouldAutoOpenInvites =
    !isOnboardingInvitesPage &&
    pendingInvitesQuery.isSuccess &&
    !pendingInvitesQuery.isFetching &&
    (pendingInvitesQuery.data?.inviteCount ?? 0) > 0 &&
    (tenantMemberships?.length ?? 0) > 0;
  const [prevShouldAutoOpenInvites, setPrevShouldAutoOpenInvites] =
    useState(false);
  if (shouldAutoOpenInvites !== prevShouldAutoOpenInvites) {
    setPrevShouldAutoOpenInvites(shouldAutoOpenInvites);
    if (shouldAutoOpenInvites) {
      setInviteModalOpen(true);
    }
  }

  if (!currentUser) {
    return <Loading />;
  }

  return (
    <SupportChat user={currentUser}>
      <AppLayout
        banner={
          meta &&
          'authDisabled' in meta &&
          meta.authDisabled &&
          !authBannerDismissed ? (
            <AuthDisabledBanner
              onDismiss={() => {
                try {
                  localStorage.setItem(
                    'auth-disabled-banner-dismissed',
                    'true',
                  );
                } catch {
                  /* empty */
                }
                setAuthBannerDismissed(true);
              }}
            />
          ) : isControlPlaneEnabled && !isOnboardingPage ? (
            <div>
              <MembershipClaims />
            </div>
          ) : undefined
        }
        header={
          <TopNav
            user={currentUser}
            tenantMemberships={tenantMemberships || []}
            onboardingActive={onboardingOpen}
          />
        }
        overlay={
          // Mounted only while open, and keyed by tenant: its polling stops on
          // close and no state leaks across a tenant switch.
          onboardingMatch ? (
            <OnboardingModal
              key={onboardingTenant}
              path={onboardingMatch.search.path ?? null}
              step={onboardingMatch.search.step}
              onNavigate={navigateOnboarding}
              onClose={closeOnboarding}
            />
          ) : undefined
        }
        footer={
          isTenantPage && DevtoolsFooter ? (
            <Suspense fallback={null}>
              <DevtoolsFooter />
            </Suspense>
          ) : undefined
        }
        // Tenant routes (v1 shell) own their internal scrolling; everything else scrolls here.
        contentScroll={!isTenantPage}
      >
        <OutletWithContext context={ctx} />
      </AppLayout>

      <Dialog
        open={newTenantModalOpen}
        onOpenChange={(open) => {
          setNewTenantModalOpen(open);
          if (!open) {
            setNewTenantUpgradeOpen(false);
          }
        }}
      >
        <DialogContent
          className={cn(
            setupCardDialogClassName,
            'max-h-[85vh] overflow-y-auto',
            newTenantUpgradeOpen ? 'max-w-2xl' : 'max-w-xl',
          )}
        >
          <DialogTitle className="sr-only">
            {newTenantUpgradeOpen
              ? 'Upgrade to Pay as you Go'
              : 'Create a new tenant'}
          </DialogTitle>
          <NewTenantSaverForm
            framed
            defaultOrganizationId={defaultOrganizationId}
            allTenantTags={newTenantAllTags}
            onGateChange={setNewTenantUpgradeOpen}
            onUpgradeNavigate={() => {
              setDefaultOrganizationId(undefined);
              setNewTenantAllTags([]);
              setNewTenantUpgradeOpen(false);
              setNewTenantModalOpen(false);
            }}
            afterSave={(result) => {
              setDefaultOrganizationId(undefined);
              setNewTenantAllTags([]);
              setNewTenantModalOpen(false);
              const tenantId =
                result.type === 'cloud'
                  ? result.tenant.id
                  : result.tenant.metadata.id;

              if (result.type === 'cloud') {
                void queryClient.prefetchQuery(
                  queries.controlPlane.subscriptionPlans(),
                );
              }

              navigate({
                to: appRoutes.tenantOverviewRoute.to,
                params: { tenant: tenantId },
              });
            }}
          />
        </DialogContent>
      </Dialog>
      {inviteModalOptions && (
        <CreateTenantInviteModal
          tenantId={inviteModalOptions.tenantId}
          organizationId={inviteModalOptions.organizationId}
          defaultEmail={inviteModalOptions.defaultEmail}
          onClose={() => setInviteModalOptions(undefined)}
          onCreated={(tenantId, invite) => {
            globalEmitter.emit('tenant-invite-created', {
              tenantId,
              invite,
            });
          }}
        />
      )}
      {orgInviteModal && (
        <OrganizationInviteMemberModal
          organizationId={orgInviteModal.organizationId}
          organizationName={orgInviteModal.organizationName}
          onClose={() => setOrgInviteModal(undefined)}
          onCreated={(invite) => {
            globalEmitter.emit('organization-invite-created', {
              organizationId: orgInviteModal.organizationId,
              invite,
            });
          }}
        />
      )}
      <WelcomeModal
        tenantId={tenant?.metadata.id}
        organizationId={organizationId}
        open={showWelcome}
        onClose={() => setShowWelcome(false)}
      />
      <InviteModal
        isOpen={inviteModalOpen}
        onClose={() => setInviteModalOpen(false)}
      />
    </SupportChat>
  );
}

export default function Authenticated() {
  return <AuthenticatedInner />;
}
