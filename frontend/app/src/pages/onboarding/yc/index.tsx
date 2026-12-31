import { InviteTeamStep } from './invite-team-step';
import { NewOrganizationSaverForm } from '@/components/forms/new-organization-saver-form';
import { NewTenantSaverForm } from '@/components/forms/new-tenant-saver-form';
import { SetupCard, SetupScreen } from '@/components/layout/setup-card';
import { Alert, AlertDescription } from '@/components/v1/ui/alert';
import { Button } from '@/components/v1/ui/button';
import { Label } from '@/components/v1/ui/label';
import { Spinner } from '@/components/v1/ui/loading';
import { RadioGroup, RadioGroupItem } from '@/components/v1/ui/radio-group';
import { TenantStatusType } from '@/lib/api/generated/control-plane/data-contracts';
import {
  formatCredits,
  useYCDealApi,
  ycCheckoutURL,
  ycDealTitle,
  ycErrorCode,
  ycErrorMessage,
  ycRedemptionQuery,
  ycRedemptionQueryKey,
} from '@/lib/api/yc';
import type { YCOnboarding, YCOrganizationOption } from '@/lib/api/yc';
import { clearYCDealPending } from '@/lib/yc-pending';
import { useUserUniverse } from '@/providers/user-universe';
import queryClient from '@/query-client';
import { appRoutes } from '@/router';
import { useMutation, useQuery } from '@tanstack/react-query';
import { useNavigate } from '@tanstack/react-router';
import { useEffect, useMemo, useRef, useState } from 'react';

const CREATE_ORGANIZATION = 'create';

// The YC deal onboarding: pick or create the organization the deal applies to,
// apply it, and invite the team, in one pass. Creating an organization also
// creates its first workspace, so no organization is left without one.
export default function YCOnboarding() {
  const navigate = useNavigate();
  const { organizations: userOrganizations, invalidate: invalidateUniverse } =
    useUserUniverse();
  const { ycApplyMutation, ycDismissMutation } = useYCDealApi();

  const onboarding = useQuery({ ...ycRedemptionQuery, retry: false });

  const [selected, setSelected] = useState<string>();
  const [createMode, setCreateMode] = useState(false);
  // Set once an organization has been created here. The deal still has to be
  // applied to it, and only to it: offering the picker again would let the
  // redeemer create a second organization after the first one succeeded.
  const [createdOrganizationId, setCreatedOrganizationId] = useState<string>();
  // Set when the chosen organization has no workspace: the deal needs one, so
  // the flow detours through workspace creation and comes back.
  const [needsTenantFor, setNeedsTenantFor] = useState<string>();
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
      queryClient.setQueryData(ycRedemptionQueryKey, result);
      clearYCDealPending();
      await invalidateUniverse();
    },
    onError: async (error, organizationId) => {
      const code = ycErrorCode(error);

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

      if (code === 'tenant_required') {
        // Recover against the organization this request was for, not whatever
        // the picker shows now.
        setNeedsTenantFor(organizationId);
        return;
      }

      if (code === 'card_required') {
        setCardRequired({
          organizationId,
          message:
            ycErrorMessage(error) ?? 'Add a card to activate your credits.',
          checkoutUrl: ycCheckoutURL(error),
        });
        return;
      }

      if (code === 'credits_exist') {
        setBlocked(
          ycErrorMessage(error) ??
            'This organization already has Hatchet credits.',
        );
        return;
      }

      // These mean the page is looking at stale state; re-read it rather than
      // leaving a button that cannot work.
      if (code === 'already_applied' || code === 'signed_out') {
        await queryClient.invalidateQueries({
          queryKey: ycRedemptionQueryKey,
        });
      }

      setErrors([
        ycErrorMessage(error) ??
          "We couldn't apply your deal. Please try again.",
      ]);
    },
  });

  // Returning from the card checkout carries the organization it was for, so
  // the deal is applied without making the redeemer pick it again.
  const resumed = useRef(false);
  // Read once, during render: the card checkout returns with the organization
  // it was for, and the flow holds its place until that apply lands.
  const resumeOrganizationId = useMemo(
    () => new URLSearchParams(window.location.search).get('apply'),
    [],
  );
  const applyMutate = apply.mutate;

  useEffect(() => {
    if (resumed.current || !resumeOrganizationId) {
      return;
    }

    resumed.current = true;
    applyMutate(resumeOrganizationId);
  }, [applyMutate, resumeOrganizationId]);

  const data = onboarding.data;
  const organizations = data?.organizations ?? [];

  // Plain filters over a handful of rows; memoizing them would only add a
  // dependency on an array identity that changes every render.
  const eligible = organizations.filter((org) => org.isOwner && !org.hasDeal);
  const ineligible = organizations.filter((org) => !org.isOwner || org.hasDeal);

  // Lands in the workspace the deal was applied to, rather than wherever the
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
          description="Your deal is still attached to this browser. This was a problem reaching Hatchet."
          footer={
            <>
              <Button
                variant="ghost"
                onClick={() =>
                  void navigate({ to: appRoutes.authenticatedRoute.to })
                }
              >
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
              Nothing has been used up. You can also reopen the link from your
              email.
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
          title="No YC deal is waiting here"
          description="Open the link from your YC deal email to start setup. If you already applied your deal, there's nothing left to do."
          footer={
            <Button
              onClick={() =>
                void navigate({ to: appRoutes.authenticatedRoute.to })
              }
            >
              Go to Hatchet
            </Button>
          }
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
          title={`Sign in to apply ${ycDealTitle(redemption)}`}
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
        dealTitle={ycDealTitle(redemption)}
        creditsApplied={
          redemption.creditCents
            ? formatCredits(redemption.creditCents)
            : undefined
        }
        onFinish={() => finish(organizationId)}
      />
    );
  }

  if (blocked) {
    return (
      <SetupScreen>
        <SetupCard
          title="We'll finish this one by hand"
          description={blocked}
          footer={
            <Button
              onClick={() =>
                void navigate({ to: appRoutes.authenticatedRoute.to })
              }
            >
              Go to Hatchet
            </Button>
          }
        >
          <Alert>
            <AlertDescription>
              Your deal is not lost: it stays on this browser, and support can
              apply it once they have checked the existing credits.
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
                    window.location.assign(checkoutUrl);
                  }}
                >
                  Link card
                </Button>
              ) : (
                <Button
                  onClick={() => apply.mutate(cardRequired.organizationId)}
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
              <Button
                variant="ghost"
                onClick={() =>
                  void navigate({ to: appRoutes.authenticatedRoute.to })
                }
              >
                Go to Hatchet
              </Button>
              <Button
                onClick={() => apply.mutate(resumeOrganizationId)}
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

  // The chosen organization has no workspace. One is required before the deal
  // can be applied, so create it here and then apply.
  if (needsTenantFor) {
    return (
      <SetupScreen>
        <NewTenantSaverForm
          framed
          defaultOrganizationId={needsTenantFor}
          defaultTenantName="development"
          afterSave={(result) => {
            setNeedsTenantFor(undefined);

            if (result.type === 'cloud') {
              apply.mutate(result.organizationId);
            }
          }}
        />
      </SetupScreen>
    );
  }

  // The organization exists but the deal is not on it yet, which is where a
  // failed apply after creation lands. Retrying targets that organization.
  if (createdOrganizationId) {
    return (
      <SetupScreen>
        <SetupCard
          title={`Apply ${ycDealTitle(redemption)}`}
          description="Your organization and workspace are ready. One step left: applying the deal to them."
          footer={
            <Button
              onClick={() => apply.mutate(createdOrganizationId)}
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
                Your YC credits apply to this organization's billing.
              </AlertDescription>
            </Alert>
          )}
        </SetupCard>
      </SetupScreen>
    );
  }

  const creating = createMode || organizations.length === 0;

  if (creating) {
    return (
      <SetupScreen>
        <SetupCard
          title={`Set up Hatchet for ${ycDealTitle(redemption)}`}
          description="Create your organization and first workspace. Your YC deal is applied to this organization as soon as it exists."
          footer={
            organizations.length > 0 ? (
              <Button variant="ghost" onClick={() => setCreateMode(false)}>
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
              return apply.mutateAsync(organization.metadata.id).then(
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
        title={`Apply ${ycDealTitle(redemption)}`}
        description="Choose the organization to apply your YC deal to. A deal applies to one organization, and only an owner can apply it."
        footer={
          <Button
            onClick={() => {
              if (choice === CREATE_ORGANIZATION) {
                setCreateMode(true);
                return;
              }

              apply.mutate(choice);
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
        {organization.activeTenants === 0 ? (
          <span className="text-muted-foreground">
            {' '}
            — no workspace yet, you'll create one next
          </span>
        ) : null}
      </Label>
    </div>
  );
}
