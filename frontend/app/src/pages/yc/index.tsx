import { SetupCard, SetupScreen } from '@/components/layout/setup-card';
import { Alert, AlertDescription } from '@/components/v1/ui/alert';
import { Button } from '@/components/v1/ui/button';
import { Spinner } from '@/components/v1/ui/loading';
import { getApiErrorStatus } from '@/lib/api/api';
import { useUserApi } from '@/lib/api/user-wrapper';
import {
  useYCDealApi,
  getYCDealTitle,
  getYCErrorCode,
  getYCErrorMessage,
  ycRedemptionQueryKey,
} from '@/lib/api/yc';
import type { YCOnboarding } from '@/lib/api/yc';
import { reloadToLogin } from '@/lib/redirect';
import {
  clearInitialYCDealToken,
  initialYCDealToken,
} from '@/lib/yc-link-bootstrap';
import { clearYCDealPending, markYCDealPending } from '@/lib/yc-pending';
import { useUserUniverse } from '@/providers/user-universe';
import queryClient from '@/query-client';
import { appRoutes } from '@/router';
import { useMutation } from '@tanstack/react-query';
import { useNavigate } from '@tanstack/react-router';
import { useRef, useState } from 'react';
import type { ReactNode } from 'react';

// Codes the control plane uses for a link that will never work again. Anything
// else (a network failure, a 5xx, a rate limit) is worth another attempt with
// the token still in memory: an outage between the browser and the control
// plane must not read as a dead link. The disabled code already covers a deal
// flow that is deliberately switched off.
const TERMINAL_CODES = new Set(['invalid_link', 'expired_link', 'disabled']);

function isTerminalClaimError(error: unknown): boolean {
  const code = getYCErrorCode(error);
  if (code) {
    return TERMINAL_CODES.has(code);
  }

  const status = getApiErrorStatus(error);

  return status === 400 || status === 403;
}

// The landing page for the link YC redeemers get by email. The token arrives in
// the fragment and is captured at startup, so by the time this renders it is
// only in memory and the address bar is clean.
export default function YCDealLink() {
  const [token] = useState(initialYCDealToken);
  const navigate = useNavigate();
  const { ycClaimMutation } = useYCDealApi();
  const { invalidate: invalidateUserUniverse, logoutMutation } =
    useUserUniverse();
  const { userUpdateLogoutMutation, userGetCurrentQuery } = useUserApi();
  const [claimed, setClaimed] = useState<YCOnboarding>();
  const [error, setError] = useState<{
    message: string;
    isTerminal: boolean;
  }>();
  const hasClaimed = useRef(false);

  const signOut = useMutation({
    ...userUpdateLogoutMutation(),
    onSettled: () => {
      // The deal cookie outlives the session, so signing in again lands back
      // in the same flow.
      reloadToLogin();
    },
  });

  const claim = useMutation({
    ...ycClaimMutation(),
    onMutate: () => {
      setError(undefined);
      // Marked before the request: a claim that establishes the deal cookie
      // and then hands off to an MFA challenge never reaches onSuccess, and
      // this marker is what brings the redeemer back to the flow afterwards.
      markYCDealPending();
    },
    onSuccess: async (onboarding: YCOnboarding) => {
      // The link has been used; nothing that stays loaded needs it any more.
      clearInitialYCDealToken();
      setClaimed(onboarding);
      queryClient.setQueryData(ycRedemptionQueryKey, onboarding);

      if (onboarding.requiresSso) {
        return;
      }

      // The page may have been opened signed out, leaving a failed
      // current-user lookup in the cache. Refresh it before the app shell
      // reads it, as the magic-link page does.
      if (onboarding.signedInEmail) {
        await queryClient.refetchQueries({
          queryKey: userGetCurrentQuery().queryKey,
        });
      }

      await invalidateUserUniverse();

      // Signed in as someone else: the redeemer decides whether to continue
      // with this account or switch, so stay here and ask.
      if (
        onboarding.signedInEmail &&
        onboarding.signedInEmail !== onboarding.redemption.email
      ) {
        return;
      }

      await navigate({ to: appRoutes.ycOnboardingRoute.to, replace: true });
    },
    onError: (claimError) => {
      const isTerminal = isTerminalClaimError(claimError);

      if (isTerminal) {
        clearInitialYCDealToken();
        clearYCDealPending();
      }

      setError({
        message:
          getYCErrorMessage(claimError) ??
          (isTerminal
            ? 'This deal link is invalid.'
            : "We couldn't open your YC deal."),
        isTerminal,
      });
    },
  });

  const claimMutate = claim.mutate;

  // Opening the link does not use it. A mail scanner that runs the page would
  // otherwise spend the link's one sign-in, create the account and start the
  // onboarding before the redeemer ever saw it, which is why the ordinary
  // login link asks for a click too.
  const start = () => {
    if (!token || hasClaimed.current) {
      return;
    }

    hasClaimed.current = true;
    claimMutate(token);
  };

  if (!token) {
    return (
      <Shell>
        <SetupCard
          title="This deal link is incomplete"
          description="Open the link from your email again, or forward the email to support@hatchet.run and we'll help."
          footer={<GoToSignIn />}
        >
          <Alert>
            <AlertDescription>
              A deal link carries its credential after the # in the address, so
              a copied link has to be copied whole.
            </AlertDescription>
          </Alert>
        </SetupCard>
      </Shell>
    );
  }

  if (error) {
    return (
      <Shell>
        <SetupCard
          title={
            getYCErrorCode(claim.error) === 'expired_link'
              ? 'This deal link has expired'
              : error.isTerminal
                ? "This deal link can't be used"
                : "We couldn't open your YC deal"
          }
          description={error.message}
          footer={
            error.isTerminal ? (
              <GoToSignIn />
            ) : (
              <>
                <GoToSignIn />
                <Button
                  onClick={() => {
                    hasClaimed.current = false;
                    start();
                  }}
                  disabled={claim.isPending}
                >
                  {claim.isPending ? 'Trying again…' : 'Try again'}
                </Button>
              </>
            )
          }
        >
          <Alert variant={error.isTerminal ? 'destructive' : undefined}>
            <AlertDescription>
              {error.isTerminal
                ? 'Email support@hatchet.run and we will send you a new link.'
                : 'Your link is still valid, and nothing has been used up.'}
            </AlertDescription>
          </Alert>
        </SetupCard>
      </Shell>
    );
  }

  if (claimed?.requiresSso) {
    return (
      <Shell>
        <SetupCard
          title="Sign in with SSO to continue"
          description={`${claimed.redemption.email} belongs to an organization that requires single sign-on. Sign in, and your YC deal will be waiting.`}
          footer={
            <Button onClick={() => reloadToLogin()}>Go to sign in</Button>
          }
        >
          <Alert>
            <AlertDescription>
              Your deal stays attached to this browser while you sign in.
            </AlertDescription>
          </Alert>
        </SetupCard>
      </Shell>
    );
  }

  if (
    claimed?.signedInEmail &&
    claimed.signedInEmail !== claimed.redemption.email
  ) {
    return (
      <Shell>
        <SetupCard
          title={`Continue setting up ${getYCDealTitle(claimed.redemption)}`}
          description={`You're signed in as ${claimed.signedInEmail}. You can apply the deal to an organization you own with this account, or sign in as ${claimed.redemption.email} instead.`}
          footer={
            <>
              <Button
                variant="ghost"
                onClick={() => signOut.mutate()}
                disabled={signOut.isPending || logoutMutation.isPending}
              >
                Use a different account
              </Button>
              <Button
                onClick={() =>
                  void navigate({
                    to: appRoutes.ycOnboardingRoute.to,
                    replace: true,
                  })
                }
              >
                Continue
              </Button>
            </>
          }
        >
          <Alert>
            <AlertDescription>
              Your deal stays available for two weeks, whichever account you
              sign in with.
            </AlertDescription>
          </Alert>
        </SetupCard>
      </Shell>
    );
  }

  if (claim.isPending || claimed) {
    return (
      <Shell>
        <SetupCard title="Opening your YC deal" description="One moment.">
          <div className="flex justify-center py-4">
            <Spinner />
          </div>
        </SetupCard>
      </Shell>
    );
  }

  // Nothing has been used yet: the link is only spent once this is clicked.
  return (
    <Shell>
      <SetupCard
        title="Set up your YC deal"
        description="Continue only if you just opened this from your YC deal email. The link signs you in once, and stays good for your deal for two weeks."
        footer={<Button onClick={start}>Continue</Button>}
      >
        <Alert>
          <AlertDescription>
            If you already have a Hatchet account, you can sign in with it
            instead and your deal will be waiting.
          </AlertDescription>
        </Alert>
      </SetupCard>
    </Shell>
  );
}

function Shell({ children }: { children: ReactNode }) {
  return <SetupScreen>{children}</SetupScreen>;
}

function GoToSignIn() {
  return (
    <Button variant="outline" onClick={() => reloadToLogin()}>
      Go to sign in
    </Button>
  );
}
