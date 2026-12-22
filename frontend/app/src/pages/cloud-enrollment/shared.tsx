import { SetupCard } from '@/components/layout/setup-card';
import { Button } from '@/components/v1/ui/button';
import { copyTextToClipboard } from '@/lib/clipboard';
import { Check, Copy } from 'lucide-react';
import { useEffect, useState } from 'react';
import type { ComponentProps } from 'react';

export function EnrollmentCard(props: ComponentProps<typeof SetupCard>) {
  return (
    <SetupCard
      {...props}
      className="ph-no-capture ph-no-record sentry-block max-md:mt-10"
      bodyClassName="space-y-4 text-sm"
    />
  );
}

export function EnrollmentDisabled() {
  return (
    <p role="status" className="text-sm text-muted-foreground">
      Self-hosted enrollment is off for this organization.{' '}
      <a
        href="mailto:support@hatchet.run?subject=Enable%20self-hosted%20enrollment"
        className="text-primary underline"
      >
        Contact us
      </a>{' '}
      to enable it.
    </p>
  );
}

export function AccessSummary({ organization }: { organization?: string }) {
  return (
    <div className="space-y-2 text-sm">
      <p>
        <strong className="font-medium">
          This affects the entire installation.
        </strong>{' '}
        Cloud manages sign-in for all users and access to every non-internal
        tenant.
      </p>
      <OwnerAccess organization={organization} />
      <DataSharingDetails />
    </div>
  );
}

export function OwnerAccess({ organization }: { organization?: string }) {
  return (
    <>
      <p>
        {organization ? (
          <>
            Owners of{' '}
            <strong className="font-medium break-all">{organization}</strong>
          </>
        ) : (
          'Cloud organization owners'
        )}{' '}
        immediately gain owner access to each imported tenant. They can view run
        payloads only if they have network access to your private API.
      </p>
      <p>
        Other members must sign in to Cloud with the same verified email and
        claim access to each tenant. Cloud does not create accounts or send
        invitations for them.
      </p>
    </>
  );
}

export function DataSharingDetails() {
  return (
    <details className="text-muted-foreground">
      <summary className="cursor-pointer text-foreground font-medium">
        What data is shared?
      </summary>
      <dl className="mt-3 grid gap-3 border-l pl-4 text-sm">
        <div>
          <dt className="font-medium text-foreground">
            Stored in Cloud on approval
          </dt>
          <dd>
            The installation’s public key, shard name and both client addresses.
          </dd>
        </div>
        <div>
          <dt className="font-medium text-foreground">
            Shared during import and identity sync
          </dt>
          <dd>
            Tenant names, slugs and deletion records, plus active members’ email
            addresses, roles and payload permissions. These records include IDs
            and timestamps. Cloud sends names, emails and access back to your
            installation for organization owners and members who claim access.
          </dd>
        </div>
        <div>
          <dt className="font-medium text-foreground">
            Excluded from enrollment
          </dt>
          <dd>
            Passwords, existing API tokens, private keys, workflow definitions,
            run history, payloads and logs stay on your infrastructure. You
            can’t query self-hosted audit logs in Cloud.
          </dd>
        </div>
      </dl>
    </details>
  );
}

export function CopyButton({
  text,
  label,
  primary = false,
}: {
  text: string;
  label: string;
  primary?: boolean;
}) {
  const [state, setState] = useState<'idle' | 'copied' | 'failed'>('idle');
  useEffect(() => {
    if (state === 'idle') {
      return;
    }
    const timer = window.setTimeout(() => setState('idle'), 3000);
    return () => window.clearTimeout(timer);
  }, [state]);
  return (
    <Button
      type="button"
      size="sm"
      variant={primary ? 'default' : 'outline'}
      onClick={async () => {
        try {
          await copyTextToClipboard(text);
          setState('copied');
        } catch {
          setState('failed');
        }
      }}
    >
      {state === 'copied' ? (
        <Check className="mr-2 size-4" />
      ) : (
        <Copy className="mr-2 size-4" />
      )}
      <span aria-live="polite">
        {state === 'copied'
          ? 'Copied'
          : state === 'failed'
            ? 'Copy failed'
            : label}
      </span>
    </Button>
  );
}
