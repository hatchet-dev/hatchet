import { InviteTeamStep } from './invite-team-step';
import { nextRetryDelay } from './plan-change-retry';
import { NewOrganizationSaverForm } from '@/components/forms/new-organization-saver-form';
import { SetupCard, SetupScreen } from '@/components/layout/setup-card';
import { Alert, AlertDescription } from '@/components/v1/ui/alert';
import { Button } from '@/components/v1/ui/button';
import { Label } from '@/components/v1/ui/label';
import { Spinner } from '@/components/v1/ui/loading';
import { RadioGroup, RadioGroupItem } from '@/components/v1/ui/radio-group';
import { TenantStatusType } from '@/lib/api/generated/control-plane/data-contracts';
import {
  formatCredits,
  getYCOfferLabel,
  isAlumniOffer,
  useYCDealApi,
  getYCCheckoutURL,
  getYCDealTitle,
  getYCErrorCode,
  getYCErrorMessage,
  ycRedemptionQuery,
  ycRedemptionQueryKey,
} from '@/lib/api/yc';
import type {
  YCOnboarding,
  YCOrganizationOption,
  YCRedemption,
} from '@/lib/api/yc';
import {
  clearYCDealPending,
  isResumableYCCheckout,
  markYCCheckoutStarted,
} from '@/lib/yc-pending';
import { useUserUniverse } from '@/providers/user-universe';
import queryClient from '@/query-client';
import { appRoutes } from '@/router';
import { useMutation, useQuery } from '@tanstack/react-query';
import { useNavigate } from '@tanstack/react-router';
import { useCallback, useEffect, useMemo, useRef, useState } from 'react';

const CREATE_ORGANIZATION = 'create';

// What the deal gave this organization, phrased for the screens that report
// it: the credit amount once it is known, or the alumni discount.
function appliedSummary(redemption: YCRedemption): string | undefined {
  if (isAlumniOffer(redemption)) {
    return getYCOfferLabel(redemption);
  }

  return redemption.creditCents
    ? `${formatCredits(redemption.creditCents)} in credits`
    : undefined;
}

// Organizations whose post-checkout apply has already been fired. This lives
// outside the component on purpose: a remount (StrictMode does one in
// development) resets component state, and a second apply racing the first
// ends with whichever response lands last deciding what the redeemer sees.
const resumedApplies = new Set<string>();

// The YC deal onboarding: pick or create the organization the deal applies to,
// apply it, and invite the team, in one pass. Creating an organization also
// creates its first tenant, so no organization is left without one.
export default function YCOnboarding() {
  const navigate = useNavigate();
  const { organizations: userOrganizations, invalidate: invalidateUniverse } =
    useUserUniverse();
  const { ycApplyMutation, ycDismissMutation } = useYCDealApi();

  const onboarding = useQuery({ ...ycRedemptionQuery, retry: false });

  const [selected, setSelected] = useState<string>();
  const [isCreateMode, setIsCreateMode] = useState(false);
  // Set once an organization has been created here. The deal still has to be
  // applied to it, and only to it: offering the picker again would let the
  // redeemer create a second organization after the first one succeeded.
  const [createdOrganizationId, setCreatedOrganizationId] = useState<string>();
  const [errors, setErrors] = useState<string[]>([]);
  // Credits are billing credit, so they only come off invoices: an
  // organization that is not billed has to add a card first. The control plane
  // hands back the checkout that gets it there.
  const [cardRequired, setCardRequired] = useState<{
    organizationId: string;
    message: string;
    checkoutUrl?: string;
  }>();
  // An organization that already holds credits is a decision for a person, the
  // same cross-program block the startup program applies.
  const [blocked, setBlocked] = useState<string>();
  // The billing provider is busy with another operation for this customer. The
  // flow waits it out rather than reporting a failure for something that
  // clears on its own.
  const [isBillingBusy, setIsBillingBusy] = useState(false);
  // The wait, across attempts: when it started, how many we have made, and the
  // timer for the next one. Refs because a retry is scheduled from a callback
  // and has to survive the renders in between.
  const waitStartedAt = useRef<number>();
  const waitAttempts = useRef(0);
  const waitTimer = useRef<ReturnType<typeof setTimeout>>();

  const stopWaiting = useCallback(() => {
    if (waitTimer.current !== undefined) {
      clearTimeout(waitTimer.current);
      waitTimer.current = undefined;
    }

    waitStartedAt.current = undefined;
    waitAttempts.current = 0;
  }, []);

  // A flow left mid-wait does not keep applying in the background.
  useEffect(() => stopWaiting, [stopWaiting]);

  // Finishing the flow is what drops the deal cookie. It deliberately outlives
  // the grant so the invite step keeps resolving the redemption across a
  // refocus or a reload.
  const dismiss = useMutation({ ...ycDismissMutation() });

  const apply = useMutation({
    ...ycApplyMutation(),
    onMutate: async () => {
      setErrors([]);
      setCardRequired(undefined);
      setBlocked(undefined);
      // An in-flight read would otherwise land after the apply and overwrite
      // the applied redemption with its older view of it.
      await queryClient.cancelQueries({ queryKey: ycRedemptionQueryKey });
    },
    onSuccess: async (result: YCOnboarding) => {
      stopWaiting();
      setIsBillingBusy(false);
      queryClient.setQueryData(ycRedemptionQueryKey, result);
      clearYCDealPending();
      await invalidateUniverse();
    },
    onError: async (error, input) => {
      const { organization: organizationId } = input;
      const code = getYCErrorCode(error);

      // The billing provider is still busy with another operation for this
      // customer. Keep waiting: the control plane already waited a few
      // seconds, and this clears on its own.
      if (code === 'plan_change_in_progress') {
        const startedAt = waitStartedAt.current ?? Date.now();
        waitStartedAt.current = startedAt;

        const delay = nextRetryDelay(
          waitAttempts.current,
          Date.now() - startedAt,
        );

        if (delay !== undefined) {
          waitAttempts.current += 1;
          setIsBillingBusy(true);

          waitTimer.current = setTimeout(() => {
            waitTimer.current = undefined;
            applyRef.current(input);
          }, delay);

          return;
        }

        // Out of patience rather than out of hope: say so, and leave the
        // retry to them.
        stopWaiting();
        setIsBillingBusy(false);
        setErrors([
          getYCErrorMessage(error) ??
            "This organization's billing is being changed. Please try again.",
        ]);

        return;
      }

      stopWaiting();
      setIsBillingBusy(false);

      // No code means the response never arrived: a timeout, a dropped
      // connection, a 5xx. The grant may well have landed, so ask rather than
      // guess, and only report a failure if the deal really is unapplied.
      if (!code) {
        const latest = await queryClient
          .fetchQuery(ycRedemptionQuery)
          .catch(() => null);

        if (latest?.redemption.status === 'APPLIED') {
          clearYCDealPending();
          await invalidateUniverse();
          return;
        }
      }

      if (code === 'card_required') {
        setCardRequired({
          organizationId,
          message:
            getYCErrorMessage(error) ?? 'Add a card to activate your credits.',
          checkoutUrl: getYCCheckoutURL(error),
        });
        return;
      }

      if (code === 'credits_exist') {
        setBlocked(
          getYCErrorMessage(error) ??
            'This organization already has Hatchet credits.',
        );
        return;
      }

      // These mean the page is looking at stale state, or that another
      // request got there first; re-read it rather than leaving a button that
      // cannot work.
      if (
        code === 'already_applied' ||
        code === 'apply_in_progress' ||
        code === 'signed_out'
      ) {
        const latest = await queryClient
          .fetchQuery(ycRedemptionQuery)
          .catch(() => null);

        // Already applied is the state the redeemer was asking for, so it is
        // not worth an error screen.
        if (latest?.redemption.status === 'APPLIED') {
          clearYCDealPending();
          await invalidateUniverse();
          return;
        }
      }

      setErrors([
        getYCErrorMessage(error) ??
          "We couldn't apply your deal. Please try again.",
      ]);
    },
  });

  // Returning from the card checkout carries the organization it was for, so
  // the deal is applied without making the redeemer pick it again. It is only
  // honoured when it matches the checkout this browser started: applying is
  // one-time and irreversible, so a crafted ?apply=<org> link must not be able
  // to spend someone's deal on an organization they never picked.
  //
  // Read once, during render: the flow holds its place until that apply lands.
  const requestedOrganizationId = useMemo(
    () => new URLSearchParams(window.location.search).get('apply'),
    [],
  );
  const applyMutate = apply.mutate;

  // The scheduled retry calls through this, so a wait that outlives a render
  // still applies with the mutation the page is using now.
  const applyRef = useRef(applyMutate);

  useEffect(() => {
    applyRef.current = applyMutate;
  }, [applyMutate]);

  // Waits for the redemption to load first: applying cancels that read, and
  // starting before it lands leaves the page with no deal to render, so a
  // card_required answer would have nowhere to show itself. It is also what
  // the checkout is matched against: the organization alone is not enough,
  // because the deal cookie is shared across tabs.
  const redemptionLoaded = onboarding.isSuccess;
  const redemptionId = onboarding.data?.redemption.id ?? '';
  const resumeOrganizationId =
    redemptionLoaded &&
    isResumableYCCheckout(requestedOrganizationId, redemptionId)
      ? requestedOrganizationId
      : null;

  useEffect(() => {
    if (
      !resumeOrganizationId ||
      !redemptionLoaded ||
      resumedApplies.has(resumeOrganizationId)
    ) {
      return;
    }

    resumedApplies.add(resumeOrganizationId);
    applyMutate({
      organization: resumeOrganizationId,
      redemption: redemptionId,
    });
  }, [applyMutate, redemptionId, redemptionLoaded, resumeOrganizationId]);

  const data = onboarding.data;
  const organizations = data?.organizations ?? [];

  // Plain filters over a handful of rows; memoizing them would only add a
  // dependency on an array identity that changes every render.
  const eligible = organizations.filter((org) => org.isOwner && !org.hasDeal);
  const ineligible = organizations.filter((org) => !org.isOwner || org.hasDeal);

  // Leaving without applying. The resume marker has to go with them, or the
  // authenticated loader sees a deal still pending and sends them straight
  // back here.
  const leave = () => {
    clearYCDealPending();
    void navigate({ to: appRoutes.authenticatedRoute.to });
  };

  // Lands in the tenant the deal was applied to, rather than wherever the
  // app root would otherwise send them.
  const finish = (organizationId?: string) => {
    dismiss.mutate();

    const organization = userOrganizations?.find(
      (candidate) => candidate.metadata.id === organizationId,
    );
    const tenant = organization?.tenants.find(
      (candidate) => candidate.status === TenantStatusType.ACTIVE,
    );

    if (tenant) {
      void navigate({
        to: appRoutes.tenantOverviewRoute.to,
        params: { tenant: tenant.id },
      });
      return;
    }

    void navigate({ to: appRoutes.authenticatedRoute.to });
  };

  if (onboarding.isLoading) {
    return <Loading title="Loading your YC deal" />;
  }

  // A failed lookup is not proof that the deal is gone: the cookie and the
  // redemption both outlive a timeout.
  if (onboarding.isError) {
    return (
      <SetupScreen>
        <SetupCard
          title="We couldn't load your YC deal"
          description="Your deal is still attached to this browser. Please try again later."
          footer={
            <>
              <Button variant="ghost" onClick={leave}>
                Go to Hatchet
              </Button>
              <Button
                onClick={() => void onboarding.refetch()}
                disabled={onboarding.isFetching}
              >
                {onboarding.isFetching ? 'Trying again…' : 'Try again'}
              </Button>
            </>
          }
        >
          <Alert>
            <AlertDescription>
              Try reopening the link from your email.
            </AlertDescription>
          </Alert>
        </SetupCard>
      </SetupScreen>
    );
  }

  if (!data) {
    return (
      <SetupScreen>
        <SetupCard
          title="Nothing to see here"
          description="You'll get an email from us to link your YC deal."
          footer={<Button onClick={leave}>Go to Hatchet</Button>}
        >
          <Alert>
            <AlertDescription>
              Links stay valid for two weeks. Email support@hatchet.run if yours
              has expired.
            </AlertDescription>
          </Alert>
        </SetupCard>
      </SetupScreen>
    );
  }

  const redemption = data.redemption;

  // Checked before anything interactive: a holder of the deal cookie who has
  // signed out still gets this page, and every step below needs an account.
  if (!data.signedInEmail) {
    return (
      <SetupScreen>
        <SetupCard
          title={`Sign in to apply ${getYCDealTitle(redemption)}`}
          description={`Your deal is held for this browser. Sign in with ${redemption.email}, or with the account that owns the organization you want the deal on.`}
          footer={
            <Button
              onClick={() => void navigate({ to: appRoutes.authLoginRoute.to })}
            >
              Go to sign in
            </Button>
          }
        >
          <Alert>
            <AlertDescription>
              Signing in does not lose your deal: it stays attached to this
              browser until you apply it.
            </AlertDescription>
          </Alert>
        </SetupCard>
      </SetupScreen>
    );
  }

  if (redemption.status === 'APPLIED' && redemption.organizationId) {
    const organizationId = redemption.organizationId;

    return (
      <InviteTeamStep
        organizationId={organizationId}
        dealTitle={getYCDealTitle(redemption)}
        applied={appliedSummary(redemption)}
        onFinish={() => finish(organizationId)}
      />
    );
  }

  // Waiting on the billing provider rather than failing in front of them. The
  // flow keeps applying in the background until it lands or the window closes.
  if (isBillingBusy) {
    return (
      <SetupScreen>
        <SetupCard
          title="Finishing your billing setup"
          description="This organization's billing is being updated, and your deal is applied as soon as that finishes."
          footer={
            <Button variant="ghost" onClick={leave}>
              Go to Hatchet
            </Button>
          }
        >
          <div className="flex flex-col items-center gap-3 py-2">
            <Spinner />
            <p className="text-sm text-muted-foreground">
              This usually takes a few seconds. Nothing is lost if you wait
              here, and nothing is lost if you leave.
            </p>
          </div>
        </SetupCard>
      </SetupScreen>
    );
  }

  if (blocked) {
    return (
      <SetupScreen>
        <SetupCard
          title="We'll finish this one by hand"
          description={blocked}
          footer={<Button onClick={leave}>Go to Hatchet</Button>}
        >
          <Alert>
            <AlertDescription>
              We'll need to check this out manually.
            </AlertDescription>
          </Alert>
        </SetupCard>
      </SetupScreen>
    );
  }

  // Credits are billing credit. An organization that is not billed would never
  // see them, so the flow pauses here until a card is on file and comes back
  // from checkout to this same page.
  if (cardRequired) {
    const checkoutUrl = cardRequired.checkoutUrl;

    return (
      <SetupScreen>
        <SetupCard
          title="Add a card"
          footer={
            <>
              <Button
                variant="ghost"
                onClick={() => setCardRequired(undefined)}
                disabled={apply.isPending}
              >
                Back
              </Button>
              {checkoutUrl ? (
                <Button
                  onClick={() => {
                    markYCCheckoutStarted({
                      organization: cardRequired.organizationId,
                      redemption: redemption.id,
                    });
                    window.location.assign(checkoutUrl);
                  }}
                >
                  Link card
                </Button>
              ) : (
                <Button
                  onClick={() =>
                    apply.mutate({
                      organization: cardRequired.organizationId,
                      redemption: redemption.id,
                    })
                  }
                  disabled={apply.isPending}
                >
                  {apply.isPending ? 'Applying…' : 'Try again'}
                </Button>
              )}
            </>
          }
        >
          <p className="text-sm text-muted-foreground">
            {cardRequired.message}
          </p>
        </SetupCard>
      </SetupScreen>
    );
  }

  // Back from the card checkout. Every state that could resolve the apply is
  // checked above, so while it is in flight this holds the screen: the picker
  // underneath reflects a half-applied deal and reads as nonsense.
  if (resumeOrganizationId && apply.isPending) {
    return <Loading title="Applying your YC deal" />;
  }

  // The resumed apply failed. Saying so beats dropping the redeemer back on a
  // picker that looks like nothing happened.
  if (resumeOrganizationId && errors.length > 0) {
    return (
      <SetupScreen>
        <SetupCard
          title="We couldn't apply your deal"
          footer={
            <>
              <Button variant="ghost" onClick={leave}>
                Go to Hatchet
              </Button>
              <Button
                onClick={() =>
                  apply.mutate({
                    organization: resumeOrganizationId,
                    redemption: redemption.id,
                  })
                }
                disabled={apply.isPending}
              >
                {apply.isPending ? 'Applying…' : 'Try again'}
              </Button>
            </>
          }
        >
          <p className="text-sm text-muted-foreground">{errors[0]}</p>
        </SetupCard>
      </SetupScreen>
    );
  }

  // The organization exists but the deal is not on it yet, which is where a
  // failed apply after creation lands. Retrying targets that organization.
  if (createdOrganizationId) {
    return (
      <SetupScreen>
        <SetupCard
          title={`Apply ${getYCDealTitle(redemption)}`}
          description="Your organization and tenant are ready. One step left: applying the deal to them."
          footer={
            <Button
              onClick={() =>
                apply.mutate({
                  organization: createdOrganizationId,
                  redemption: redemption.id,
                })
              }
              disabled={apply.isPending}
            >
              {apply.isPending ? 'Applying…' : 'Apply deal'}
            </Button>
          }
        >
          {errors.length > 0 ? (
            <Alert variant="destructive">
              <AlertDescription>{errors[0]}</AlertDescription>
            </Alert>
          ) : (
            <Alert>
              <AlertDescription>
                {isAlumniOffer(redemption)
                  ? `Your ${getYCOfferLabel(redemption)} applies to this organization's billing.`
                  : "Your YC credits apply to this organization's billing."}
              </AlertDescription>
            </Alert>
          )}
        </SetupCard>
      </SetupScreen>
    );
  }

  const isCreating = isCreateMode || organizations.length === 0;

  if (isCreating) {
    return (
      <SetupScreen>
        <SetupCard
          title={`Set up Hatchet for ${getYCDealTitle(redemption)}`}
          description="Create your organization and first tenant. Your YC deal is applied to this organization as soon as it exists."
          footer={
            organizations.length > 0 ? (
              <Button variant="ghost" onClick={() => setIsCreateMode(false)}>
                Back
              </Button>
            ) : undefined
          }
        >
          <NewOrganizationSaverForm
            defaultOrganizationName={redemption.companyName ?? ''}
            defaultTenantName="development"
            afterSave={({ organization }) => {
              // Remember the organization before applying: if the apply fails,
              // the retry step above targets this one rather than reopening
              // the creation form.
              setCreatedOrganizationId(organization.metadata.id);

              // Returning the promise keeps the form in its saving state until
              // the deal is applied, so there is no gap where the organization
              // exists without it.
              return apply
                .mutateAsync({
                  organization: organization.metadata.id,
                  redemption: redemption.id,
                })
                .then(
                  () => undefined,
                  () => undefined,
                );
            }}
          />
          {errors.length > 0 ? (
            <Alert variant="destructive" className="mt-4">
              <AlertDescription>{errors[0]}</AlertDescription>
            </Alert>
          ) : null}
        </SetupCard>
      </SetupScreen>
    );
  }

  const choice = selected ?? eligible[0]?.id ?? CREATE_ORGANIZATION;

  return (
    <SetupScreen>
      <SetupCard
        title={`Apply ${getYCDealTitle(redemption)}`}
        description="Choose the organization to apply your YC deal to. A deal applies to one organization, and only an owner can apply it."
        footer={
          <Button
            onClick={() => {
              if (choice === CREATE_ORGANIZATION) {
                setIsCreateMode(true);
                return;
              }

              apply.mutate({ organization: choice, redemption: redemption.id });
            }}
            disabled={apply.isPending}
          >
            {apply.isPending ? 'Applying…' : 'Apply deal'}
          </Button>
        }
      >
        <RadioGroup
          value={choice}
          onValueChange={setSelected}
          // Changing the target mid-request would send the recovery steps to
          // the wrong organization.
          disabled={apply.isPending}
          className="gap-3"
        >
          {eligible.map((org) => (
            <OrganizationChoice key={org.id} organization={org} />
          ))}
          <div className="flex items-center gap-3">
            <RadioGroupItem value={CREATE_ORGANIZATION} id="yc-org-create" />
            <Label htmlFor="yc-org-create" className="font-normal">
              Create a new organization
            </Label>
          </div>
        </RadioGroup>

        {ineligible.length > 0 ? (
          <div className="mt-5 space-y-1 border-t border-border pt-4 text-sm text-muted-foreground">
            {ineligible.map((org) => (
              <div key={org.id}>
                {org.name} —{' '}
                {org.hasDeal
                  ? 'already has a YC deal'
                  : 'you are not an owner of this organization'}
              </div>
            ))}
          </div>
        ) : null}

        {errors.length > 0 ? (
          <Alert variant="destructive" className="mt-4">
            <AlertDescription>{errors[0]}</AlertDescription>
          </Alert>
        ) : null}
      </SetupCard>
    </SetupScreen>
  );
}

function Loading({ title }: { title: string }) {
  return (
    <SetupScreen>
      <SetupCard title={title} description="One moment.">
        <div className="flex justify-center py-4">
          <Spinner />
        </div>
      </SetupCard>
    </SetupScreen>
  );
}

function OrganizationChoice({
  organization,
}: {
  organization: YCOrganizationOption;
}) {
  return (
    <div className="flex items-center gap-3">
      <RadioGroupItem
        value={organization.id}
        id={`yc-org-${organization.id}`}
      />
      <Label htmlFor={`yc-org-${organization.id}`} className="font-normal">
        {organization.name}
      </Label>
    </div>
  );
}
