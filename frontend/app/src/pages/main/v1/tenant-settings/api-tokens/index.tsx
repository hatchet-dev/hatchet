import { SettingsPageHeader } from '../components/settings-page-header';
import {
  API_TOKEN_MANAGE_DISABLED_REASON,
  TokenActions,
} from './components/api-tokens-columns';
import { CreateTokenDialog } from './components/create-token-dialog';
import { RevokeTokenForm } from './components/revoke-token-form';
import { TokenAccessDialog } from './components/token-access-dialog';
import { EmptyState } from '@/components/v1/molecules/empty-state/empty-state';
import RelativeDate from '@/components/v1/molecules/relative-date';
import { SimpleTable } from '@/components/v1/molecules/simple-table/simple-table';
import { Button } from '@/components/v1/ui/button';
import { CodeHighlighter } from '@/components/v1/ui/code-highlighter';
import { Dialog } from '@/components/v1/ui/dialog';
import {
  Tooltip,
  TooltipContent,
  TooltipProvider,
  TooltipTrigger,
} from '@/components/v1/ui/tooltip';
import useAuthDisabled from '@/hooks/use-auth-disabled';
import { useCurrentTenantId } from '@/hooks/use-tenant';
import { useTenantRoles } from '@/hooks/use-tenant-roles';
import type { APIToken, CreateAPITokenRequest } from '@/lib/api';
import api, { queries } from '@/lib/api';
import {
  buildCatalog,
  describeTokenAccess,
} from '@/lib/api-token-capabilities';
import { getErrorStatus } from '@/lib/error-utils';
import { useApiError } from '@/lib/hooks';
import useApiMeta from '@/pages/auth/hooks/use-api-meta';
import { InfoCircledIcon } from '@radix-ui/react-icons';
import { useMutation, useQuery } from '@tanstack/react-query';
import { useState, useMemo } from 'react';

export default function APITokens() {
  const { tenantId } = useCurrentTenantId();
  const { can } = useTenantRoles();
  const canManageTokens = can('ApiTokenCreate');
  const authDisabled = useAuthDisabled();
  const { meta } = useApiMeta();
  const authDisabledToken =
    meta && 'authDisabledToken' in meta ? meta.authDisabledToken : undefined;
  const [showTokenDialog, setShowTokenDialog] = useState(false);
  const [revokeToken, setRevokeToken] = useState<APIToken | null>(null);
  const [accessToken, setAccessToken] = useState<APIToken | null>(null);

  const capabilitiesQuery = useQuery({
    ...queries.tokens.capabilities(tenantId),
    enabled: !authDisabled,
  });
  const capabilityRows = useMemo(
    () => capabilitiesQuery.data?.rows ?? [],
    [capabilitiesQuery.data],
  );
  const catalog = useMemo(() => buildCatalog(capabilityRows), [capabilityRows]);

  const listTokensQuery = useQuery({
    ...queries.tokens.list(tenantId),
    enabled: !authDisabled,
  });
  const listForbidden = getErrorStatus(listTokensQuery.error) === 403;

  const tokenColumns = useMemo(
    () => [
      {
        columnLabel: 'Name',
        cellRenderer: (token: APIToken) => <div>{token.name}</div>,
      },
      {
        columnLabel: 'Access',
        cellRenderer: (token: APIToken) => (
          <div className="flex items-center gap-1">
            {describeTokenAccess(token, capabilityRows)}
            {/* shards older than the capabilities endpoint have nothing to break down */}
            {catalog.selectable.length > 0 && (
              <Button
                variant="ghost"
                size="icon"
                className="h-6 w-6"
                aria-label={`Show the capabilities ${token.name} holds`}
                onClick={() => setAccessToken(token)}
              >
                <InfoCircledIcon className="h-4 w-4" />
              </Button>
            )}
          </div>
        ),
      },
      {
        columnLabel: 'Created',
        cellRenderer: (token: APIToken) => (
          <RelativeDate date={token.metadata.createdAt} />
        ),
      },
      {
        columnLabel: 'Expires',
        cellRenderer: (token: APIToken) => (
          <div>{new Date(token.expiresAt).toLocaleDateString()}</div>
        ),
      },
      {
        columnLabel: 'Actions',
        cellRenderer: (token: APIToken) => (
          <TokenActions
            token={token}
            onRevokeClick={(token) => {
              setRevokeToken(token);
            }}
          />
        ),
      },
    ],
    [capabilityRows, catalog],
  );

  if (authDisabled) {
    return (
      <div className="h-full w-full flex-grow">
        <div className="mx-auto px-4 py-8 sm:px-6 lg:px-8">
          <SettingsPageHeader
            title="API token settings"
            description="Authentication is disabled. Every worker uses the single built-in token below, scoped to the default tenant - creating or revoking tokens is not available."
          />
          {authDisabledToken ? (
            <CodeHighlighter language="text" code={authDisabledToken} />
          ) : (
            <EmptyState
              title="No token available"
              description="The built-in worker token could not be loaded."
            />
          )}
        </div>
      </div>
    );
  }

  return (
    <div className="h-full w-full flex-grow">
      <div className="mx-auto px-4 py-8 sm:px-6 lg:px-8">
        <SettingsPageHeader
          title="API Tokens"
          description="Create and revoke API tokens used by workers and external systems to authenticate with this tenant."
        />

        <div className="mb-4 flex flex-row items-baseline justify-end">
          {canManageTokens ? (
            <Button
              key="create-api-token"
              onClick={() => setShowTokenDialog(true)}
            >
              Create API Token
            </Button>
          ) : (
            <TooltipProvider>
              <Tooltip>
                <TooltipTrigger asChild>
                  <span tabIndex={0}>
                    <Button key="create-api-token" disabled>
                      Create API Token
                    </Button>
                  </span>
                </TooltipTrigger>
                <TooltipContent>
                  {API_TOKEN_MANAGE_DISABLED_REASON}
                </TooltipContent>
              </Tooltip>
            </TooltipProvider>
          )}
        </div>
        {(listTokensQuery.data?.rows || []).length > 0 ? (
          <SimpleTable
            columns={tokenColumns}
            data={listTokensQuery.data?.rows || []}
            rowKey={(row) => row.metadata.id}
          />
        ) : listForbidden ? (
          <EmptyState
            title="API tokens unavailable"
            description="Your role in this tenant doesn't allow viewing API tokens. Ask a tenant owner or admin if you need access."
          />
        ) : (
          <EmptyState
            title="No API tokens found"
            description="API tokens authenticate your workers and applications with the Hatchet API."
          />
        )}

        {showTokenDialog && (
          <CreateToken
            showTokenDialog={showTokenDialog}
            setShowTokenDialog={setShowTokenDialog}
            onSuccess={() => {
              void listTokensQuery.refetch();
            }}
          />
        )}
        {accessToken && (
          <Dialog open onOpenChange={() => setAccessToken(null)}>
            <TokenAccessDialog
              token={accessToken}
              access={describeTokenAccess(accessToken, capabilityRows)}
              catalog={catalog}
            />
          </Dialog>
        )}
        {revokeToken && (
          <RevokeToken
            apiToken={revokeToken}
            setShowTokenRevoke={() => setRevokeToken(null)}
            onSuccess={() => {
              setRevokeToken(null);
              void listTokensQuery.refetch();
            }}
          />
        )}
      </div>
    </div>
  );
}

function CreateToken({
  showTokenDialog,
  setShowTokenDialog,
  onSuccess,
}: {
  onSuccess: () => void;
  showTokenDialog: boolean;
  setShowTokenDialog: (show: boolean) => void;
}) {
  const { tenantId } = useCurrentTenantId();
  const [generatedToken, setGeneratedToken] = useState<string | undefined>();
  const [fieldErrors, setFieldErrors] = useState<Record<string, string>>({});
  const { handleApiError } = useApiError({
    setFieldErrors,
  });

  const createTokenMutation = useMutation({
    mutationKey: ['api-token:create', tenantId],
    mutationFn: async (data: CreateAPITokenRequest) => {
      const res = await api.apiTokenCreate(tenantId, data);
      return res.data;
    },
    onSuccess: (data) => {
      setGeneratedToken(data.token);
      onSuccess();
    },
    onError: handleApiError,
  });

  return (
    <Dialog open={showTokenDialog} onOpenChange={setShowTokenDialog}>
      <CreateTokenDialog
        isLoading={createTokenMutation.isPending}
        onSubmit={createTokenMutation.mutate}
        token={generatedToken}
        fieldErrors={fieldErrors}
      />
    </Dialog>
  );
}

function RevokeToken({
  apiToken,
  setShowTokenRevoke,
  onSuccess,
}: {
  apiToken: APIToken;
  setShowTokenRevoke: (show: boolean) => void;
  onSuccess: () => void;
}) {
  const { tenantId } = useCurrentTenantId();
  const { handleApiError } = useApiError({});

  const revokeMutation = useMutation({
    mutationKey: ['api-token:revoke', tenantId, apiToken],
    mutationFn: async () => {
      await api.apiTokenUpdateRevoke(apiToken.metadata.id);
    },
    onSuccess,
    onError: handleApiError,
  });

  return (
    <Dialog open={!!apiToken} onOpenChange={setShowTokenRevoke}>
      <RevokeTokenForm
        apiToken={apiToken}
        isLoading={revokeMutation.isPending}
        onSubmit={() => revokeMutation.mutate()}
        onCancel={() => setShowTokenRevoke(false)}
      />
    </Dialog>
  );
}
