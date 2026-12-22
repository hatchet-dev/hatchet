import { cancelEnrollment, getEnrollment, reissueEnrollment } from './api';
import type { IssuedToken } from './api';
import { BrowserAccess } from './browser-access';
import { apiOrigin } from './enrollment';
import { SetupChecklist } from './setup-checklist';
import { CopyButton, EnrollmentCard, EnrollmentDisabled } from './shared';
import { Button } from '@/components/v1/ui/button';
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from '@/components/v1/ui/dialog';
import { InlineError } from '@/components/v1/ui/inline-error';
import { Input } from '@/components/v1/ui/input';
import { Label } from '@/components/v1/ui/label';
import { Loading } from '@/components/v1/ui/loading';
import { useOrganizationEntitlements } from '@/hooks/use-organization-entitlements';
import type { OrganizationForUser } from '@/lib/api/generated/control-plane/data-contracts';
import { useQuery } from '@tanstack/react-query';
import { useBlocker } from '@tanstack/react-router';
import { useEffect, useState } from 'react';

const variable = 'HATCHET_CLOUD_ENROLLMENT_TOKEN';
const network =
  'Allow outbound HTTPS to cloud.hatchet.run and shards.hatchet.run, including long-lived HTTP/2 streams. Cloud needs no inbound access. Browsers still need access to the private API.';
const instructions = [
  'Set ' +
    variable +
    ' as a secret environment variable on the Hatchet API or Hatchet Lite deployment. Get the token through a secret manager.',
  'Restart the deployment. Remove the temporary secret once the installation connects.',
  network,
].join('\n');

export function EnrollmentProgress({
  organization,
  shard,
  approvedUrl,
  issued,
  onReissue,
  shardName,
  onDiscard,
}: {
  organization: OrganizationForUser;
  shard: string;
  approvedUrl?: string;
  issued?: IssuedToken;
  shardName?: string;
  onReissue: (token: IssuedToken) => void;
  onDiscard: () => void;
}) {
  const id = organization.metadata.id;
  const [confirm, setConfirm] = useState<'cancel' | 'reissue'>();
  const [pending, setPending] = useState(false);
  const [errors, setErrors] = useState<string[]>([]);
  const { data, isError, refetch } = useQuery({
    queryKey: ['shard-enrollment', id, shard],
    queryFn: () => getEnrollment(id, shard),
    refetchInterval: ({ state }) => {
      const status = state.data?.status;
      return status && ['waiting', 'importing', 'bound'].includes(status)
        ? 5000
        : false;
    },
    gcTime: 0,
    retry: false,
  });
  const status = data?.status;
  const stopped = status === 'expired' || status === 'conflict';
  const pendingEnrollment = status === 'waiting' || stopped;
  const { entitlements, isLoading } = useOrganizationEntitlements(
    pendingEnrollment ? id : undefined,
  );
  const disabled =
    pendingEnrollment && entitlements?.selfHostedEnrollment === false;
  const origin = data && apiOrigin(data.apiUrl);

  useBlocker({
    disabled: !issued,
    shouldBlockFn: () =>
      !window.confirm(
        'Leave setup? The token won’t be shown again. Setup will remain active.',
      ),
  });

  useEffect(() => {
    if (!issued) {
      return;
    }
    if (status && status !== 'waiting' && !pending) {
      onDiscard();
      return;
    }
    const timer = window.setTimeout(
      onDiscard,
      Date.parse(issued.expiresAt) - Date.now(),
    );
    return () => window.clearTimeout(timer);
  }, [issued, onDiscard, status, pending]);

  async function update(action: 'cancel' | 'reissue') {
    if (!origin || pending) {
      return;
    }
    setConfirm(undefined);
    setPending(true);
    setErrors([]);
    try {
      if (action === 'cancel') {
        await cancelEnrollment(id, shard);
        onDiscard();
      } else {
        const replacement = await reissueEnrollment(id, shard);
        onReissue(replacement);
      }
    } catch {
      setErrors([
        `Could not ${action} enrollment. Check owner access and the latest status before retrying.`,
      ]);
    } finally {
      await refetch();
      setPending(false);
    }
  }

  if (isError) {
    return (
      <EnrollmentCard
        title="Can’t refresh setup status"
        description={organization.name}
        footer={
          <Button size="sm" onClick={() => void refetch()}>
            Retry status
          </Button>
        }
      >
        Setup may still be running. Check your connection and organization
        access before retrying.
      </EnrollmentCard>
    );
  }
  if (!data || !status || isLoading) {
    return <Loading />;
  }
  if (!origin || (approvedUrl && approvedUrl !== origin)) {
    return (
      <EnrollmentCard
        title="Check the API address"
        description={organization.name}
      >
        <InlineError
          errors={[
            'The API address does not match the approved HTTPS origin. No sign-in token was sent. Verify the installation with your operator.',
          ]}
        />
      </EnrollmentCard>
    );
  }
  const description = (
    <span className="break-all">
      {organization.name} · {shardName ? 'Self-hosted / ' + shardName : origin}
    </span>
  );
  if (status === 'connected') {
    return (
      <BrowserAccess
        key={origin + ':' + data.tenantId}
        description={description}
        tenantId={data.tenantId}
        origin={origin}
        approved={approvedUrl === origin}
        refresh={() => void refetch()}
      />
    );
  }

  const recovery = (
    <div className="flex flex-wrap justify-end gap-2">
      <Button
        size="sm"
        variant="ghost"
        disabled={pending}
        onClick={() => setConfirm('cancel')}
      >
        Cancel setup
      </Button>
      <Button
        size="sm"
        variant={status === 'waiting' ? 'outline' : 'default'}
        disabled={pending || entitlements?.selfHostedEnrollment !== true}
        onClick={() => setConfirm('reissue')}
      >
        Replace token
      </Button>
    </div>
  );
  return (
    <EnrollmentCard
      title={status === 'cancelled' ? 'Setup cancelled' : 'Installation setup'}
      description={description}
      footer={(stopped || disabled) && recovery}
    >
      {status !== 'cancelled' && <SetupChecklist status={status} />}
      {disabled && <EnrollmentDisabled />}
      {pendingEnrollment && !entitlements && (
        <p role="alert">
          Couldn’t check enrollment access. Refresh to try again.
        </p>
      )}
      {status === 'waiting' && !disabled && (
        <>
          <div className="flex flex-wrap items-center justify-between gap-2">
            <h3 className="font-medium">
              Restart the API with the setup token
            </h3>
            <span className="text-xs text-muted-foreground">
              Expires{' '}
              {new Date(issued?.expiresAt ?? data.expiresAt).toLocaleString()}
            </span>
          </div>
          {issued ? (
            <div className="space-y-2">
              <Label htmlFor="bootstrap">One-time setup token</Label>
              <div className="flex items-center gap-2">
                <Input
                  id="bootstrap"
                  type="password"
                  readOnly
                  autoComplete="off"
                  className="min-w-0 font-mono"
                  value={issued.token}
                  onFocus={(event) => event.target.select()}
                />
                <CopyButton
                  key={issued.expiresAt}
                  primary
                  label="Copy token"
                  text={issued.token}
                />
              </div>
              <p className="text-xs text-muted-foreground">
                Save this token in a secret manager before leaving. Share it
                only with your operator.{' '}
                <Button
                  className="h-auto p-0 text-xs"
                  variant="link"
                  onClick={onDiscard}
                >
                  Hide permanently
                </Button>
              </p>
            </div>
          ) : (
            <p>
              The token cannot be shown again. If your operator has it, you can
              keep waiting.
            </p>
          )}
          <div className="space-y-3 border-t pt-4">
            <div className="flex flex-wrap items-center justify-between gap-2">
              <h3 className="font-medium">Operator instructions</h3>
              <CopyButton label="Copy instructions" text={instructions} />
            </div>
            <ol className="list-decimal space-y-2 pl-5">
              <li>
                Set{' '}
                <code className="select-all break-all rounded bg-muted px-1 py-0.5 text-xs">
                  {variable}
                </code>{' '}
                as a secret environment variable on the Hatchet API or Hatchet
                Lite deployment.
              </li>
              <li>Restart the deployment. This page updates automatically.</li>
            </ol>
            <details>
              <summary className="cursor-pointer font-medium">
                Network requirements
              </summary>
              <p className="mt-2 text-muted-foreground">{network}</p>
            </details>
          </div>
          <p className="text-xs text-muted-foreground">
            Bookmark this page to resume setup. The URL does not contain the
            token.
          </p>
          <details className="border-t pt-4">
            <summary className="cursor-pointer font-medium">
              Lost the token or need to stop?
            </summary>
            <p className="my-3 text-muted-foreground">
              Replacing the token invalidates the old one. Cancelling setup
              releases the shard name.
            </p>
            {recovery}
          </details>
        </>
      )}
      {(status === 'importing' || status === 'bound') && (
        <>
          <p>
            {status === 'importing'
              ? 'The installation must save owner access and connect before dashboard access starts. If setup stalls, check the installation API logs. The API retries interrupted setup automatically.'
              : 'The installation confirmed owner access but is now disconnected. Check the API logs and outbound network access.'}
          </p>
          <p className="text-muted-foreground">
            This page updates automatically.
          </p>
        </>
      )}
      {status === 'expired' && !disabled && (
        <p role="alert">
          <strong className="font-medium">The setup token expired.</strong>{' '}
          Replace the token, update the deployment secret and restart the API.
        </p>
      )}
      {status === 'conflict' && !disabled && (
        <p role="alert">
          <strong className="font-medium">
            Identity conflict stopped the import.
          </strong>{' '}
          No identity changes were committed by this import. Check the API logs
          for the conflicting record. Resolve the conflict before replacing the
          token and restarting the API.
        </p>
      )}
      {stopped && (
        <p className="text-muted-foreground">
          The shard name stays reserved until you cancel setup.
        </p>
      )}
      {status === 'cancelled' && (
        <p>
          Remove the temporary secret from the deployment. To start again, open
          Settings → Connect to Hatchet Cloud on your installation.
        </p>
      )}
      <InlineError errors={errors} />
      <Dialog
        open={!!confirm && (status === 'waiting' || stopped)}
        onOpenChange={(open) => {
          if (!open) {
            setConfirm(undefined);
          }
        }}
      >
        <DialogContent>
          <DialogHeader>
            <DialogTitle>
              {confirm === 'cancel'
                ? 'Cancel this setup?'
                : 'Replace the setup token?'}
            </DialogTitle>
            <DialogDescription>
              {confirm === 'cancel'
                ? 'The operator will no longer be able to use this token. The shard name will be available again.'
                : 'The current token will stop working immediately. Update the deployment secret and restart the API with the replacement.'}
            </DialogDescription>
          </DialogHeader>
          <DialogFooter>
            <Button variant="ghost" onClick={() => setConfirm(undefined)}>
              Go back
            </Button>
            <Button
              variant={confirm === 'cancel' ? 'destructive' : 'default'}
              onClick={() => confirm && void update(confirm)}
            >
              {confirm === 'cancel' ? 'Cancel setup' : 'Replace token'}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>
    </EnrollmentCard>
  );
}
