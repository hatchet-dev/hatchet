import { inferControlPlaneEnabled } from './control-plane-status';
import {
  ExchangeTokenFetchError,
  exchangeTokenIsUsable,
  exchangeTokenQueryOptions,
} from './exchange-token';
import { Api } from './generated/Api';
import { Api as CloudApi } from './generated/cloud/Api';
import { Api as ControlPlaneApi } from './generated/control-plane/Api';
import { config } from '@/config';
import { isRetryableRequestError } from '@/lib/query-retry';
import queryClient from '@/query-client';
import { isAxiosError } from 'axios';
import type { InternalAxiosRequestConfig } from 'axios';
import qs from 'qs';
import { validate as validateUuid } from 'uuid';
import { z } from 'zod';

type HttpErrorLike = {
  status?: unknown;
  response?: {
    status?: unknown;
  };
};

export function getApiErrorStatus(error: unknown): number | undefined {
  if (!error || typeof error !== 'object') {
    return undefined;
  }

  const maybeError = error as HttpErrorLike;
  const status = maybeError.status ?? maybeError.response?.status;

  return typeof status === 'number' ? status : undefined;
}

// Extend Axios config with custom fields injected by the API code generator.
// https://www.typescriptlang.org/docs/handbook/declaration-merging.html
declare module 'axios' {
  // AxiosRequestConfig is what callers pass in (and what RequestParams in the
  // generated http-client extends), so xTenantId must live here for it to be
  // accepted by api.tenantGet(id, { xTenantId: id }) without a cast.
  interface AxiosRequestConfig {
    xResources?: string[];
    // Explicitly identifies which tenant's exchange token should be used.
    // When set, the interceptor skips the request-path, location, and
    // localStorage lookups.
    xTenantId?: string;
    // Forces the exchange token interceptor to run even for non-tenant-scoped
    // endpoints (e.g. /api/v1/billing/plans).
    useExchangeToken?: boolean;
  }
  // InternalAxiosRequestConfig is what the interceptor receives after Axios
  // merges defaults, so the fields must be declared here too.
  interface InternalAxiosRequestConfig {
    xResources?: string[];
    xTenantId?: string;
    useExchangeToken?: boolean;
  }
}

const api = new Api({
  paramsSerializer: (params) => qs.stringify(params, { arrayFormat: 'repeat' }),
});

export default api;

export const cloudApi = new CloudApi({
  paramsSerializer: (params) => qs.stringify(params, { arrayFormat: 'repeat' }),
});

// Control-plane calls are all fast CRUD, but they cross regions for users on
// non-US shards; bound them well below the browser's own limit (~60s in
// Safari) so a stuck request fails into the retry path quickly.
const CONTROL_PLANE_REQUEST_TIMEOUT_MS = 15_000;

export const controlPlaneApi = new ControlPlaneApi({
  paramsSerializer: (params) => qs.stringify(params, { arrayFormat: 'repeat' }),
  timeout: CONTROL_PLANE_REQUEST_TIMEOUT_MS,
});

export function isMfaRequiredResponse(data: unknown): boolean {
  if (!data || typeof data !== 'object') {
    return false;
  }
  const body = data as { code?: unknown; message?: unknown };
  return body.code === 'mfa_required' || body.message === 'mfa_required';
}

// Pending primary logins have no access to user or tenant resources.
controlPlaneApi.instance.interceptors.response.use(
  (response) => response,
  (error: unknown) => {
    const target = `${config.BASE_PATH.replace(/\/$/, '')}/auth/mfa`;
    if (
      isAxiosError(error) &&
      isMfaRequiredResponse(error.response?.data) &&
      window.location.pathname !== target
    ) {
      window.location.assign(target);
    }
    return Promise.reject(error);
  },
);

export const SELF_HOSTED_LIST_TIMEOUT_MS =
  api.instance.defaults.timeout || 30_000;

api.instance.interceptors.request.use(exchangeTokenInterceptor);
cloudApi.instance.interceptors.request.use(exchangeTokenInterceptor);

export const CONTROL_PLANE_TENANT_STORAGE_KEY = 'controlPlaneLastTenant';

const storedTenantSchema = z.object({
  metadata: z.object({ id: z.string() }),
});

function readStoredTenantId(): string | null {
  try {
    const raw = localStorage.getItem(CONTROL_PLANE_TENANT_STORAGE_KEY);
    if (!raw) {
      return null;
    }
    const lastTenant = storedTenantSchema.safeParse(JSON.parse(raw));
    return lastTenant.success ? lastTenant.data.metadata.id : null;
  } catch {
    return null;
  }
}

function readTenantIdFromPathname(pathname: string): string | null {
  const segments = pathname.split('/').filter(Boolean);
  const tenantSegmentIndex = segments.indexOf('tenants');
  if (tenantSegmentIndex === -1) {
    return null;
  }

  const tenantId = segments[tenantSegmentIndex + 1];
  if (!tenantId || !validateUuid(tenantId)) {
    return null;
  }

  return tenantId;
}

export function readTenantIdFromLocation(): string | null {
  if (typeof window === 'undefined') {
    return null;
  }

  return readTenantIdFromPathname(window.location.pathname);
}

function readTenantIdFromRequestUrl(url: string | undefined): string | null {
  if (!url) {
    return null;
  }

  return readTenantIdFromPathname(url.split(/[?#]/, 1)[0]);
}

// The API rejects an exchange token whose tenant differs from the tenant in
// the request path, so the path is authoritative whenever it names one. The
// page location and storage can point at a different tenant than the request,
// e.g. while a tenant switch is still loading.
export function resolveExchangeTokenTenantId(
  config: Pick<InternalAxiosRequestConfig, 'xTenantId' | 'url'>,
): string | null {
  return (
    config.xTenantId ??
    readTenantIdFromRequestUrl(config.url) ??
    readTenantIdFromLocation() ??
    readStoredTenantId()
  );
}

const CONTROL_PLANE_META_QUERY_KEY = ['control-plane-metadata:get'] as const;

type ControlPlaneMetaResponse = Awaited<
  ReturnType<typeof controlPlaneApi.metadataGet>
>;

/**
 * Shared query config for control-plane metadata.
 * Exported so loaders and the hook can reuse the same key/fn/staleTime,
 * keeping a single React Query cache entry as the source of truth.
 */
export const controlPlaneMetaQuery = {
  queryKey: CONTROL_PLANE_META_QUERY_KEY,
  queryFn: async (): Promise<ControlPlaneMetaResponse | null> => {
    try {
      return await controlPlaneApi.metadataGet();
    } catch (error) {
      // The control plane doesn't appear or disappear at runtime; once we
      // have an answer (including a definitive null), keep serving it so a
      // transient failure can't flip the app into "control plane disabled"
      // mode. That would make the exchange-token interceptor skip routing
      // tenant requests to the shard apiUrl, sending them to the
      // control-plane host where those routes don't exist (hard 404s).
      const lastKnown =
        queryClient.getQueryData<ControlPlaneMetaResponse | null>(
          CONTROL_PLANE_META_QUERY_KEY,
        );
      if (lastKnown !== undefined) {
        return lastKnown;
      }

      // First load: a non-retryable 4xx (404 on OSS deployments without a
      // control plane) is a definitive "no control plane" answer. Retryable
      // statuses (408/429) are transient and must not be cached as one.
      const status = getApiErrorStatus(error);
      if (
        status &&
        status >= 400 &&
        status < 500 &&
        !isRetryableRequestError(error)
      ) {
        return null;
      }

      // First load with a transient error (network, timeout, 408/429, 5xx):
      // fail so React Query retries, rather than caching "disabled" for
      // staleTime.
      throw error;
    }
  },
  // Whether the control plane exists doesn't change at runtime, so a longer
  // staleTime just avoids blocking a request on a metadata round trip.
  staleTime: 1000 * 60 * 5,
};

/**
 * Fetches control-plane metadata (cached via React Query) and derives whether
 * the control plane is enabled. Use this in any async non-hook context (route
 * loaders, plain async functions) instead of calling the two steps separately.
 */
export async function fetchControlPlaneStatus() {
  const meta = await queryClient.fetchQuery(controlPlaneMetaQuery);
  return { meta, isControlPlaneEnabled: inferControlPlaneEnabled(meta?.data) };
}

async function resolveControlPlaneEnabled(): Promise<boolean> {
  return (await fetchControlPlaneStatus()).isControlPlaneEnabled;
}

/**
 * Exchange-token request interceptor.
 *
 * When control plane is active, tenant-scoped OSS API requests are
 * transparently authenticated with an exchange token and routed to the OSS apiUrl.
 * The destination can be customer-operated. Treat response values as untrusted
 * text and validate any navigation targets independently of the API response.
 *
 * If the exchange token cannot be obtained (e.g. network error), the request
 * is rejected with the token error. Proceeding unchanged would send the
 * request to the control-plane host, where OSS routes don't exist, and the
 * resulting 404 is both misleading and never retried by React Query.
 */
export async function exchangeTokenInterceptor(
  config: InternalAxiosRequestConfig,
) {
  const resources = config.xResources ?? [];
  if (!resources.includes('tenant') && !config.useExchangeToken) {
    return config;
  }

  const cpEnabled = await resolveControlPlaneEnabled();

  // xTenantId takes precedence — callers that intentionally target a tenant
  // other than the current page tenant set it explicitly. Otherwise the
  // interceptor uses the tenant in the request path, then the one encoded in
  // window.location, then storage.
  const tenantId = resolveExchangeTokenTenantId(config);

  if (!cpEnabled) {
    return config;
  }
  if (!tenantId) {
    return config;
  }

  try {
    const options = exchangeTokenQueryOptions(tenantId, () =>
      controlPlaneApi.exchangeTokenCreate(tenantId).then((r) => r.data),
    );
    let exchangeToken = await queryClient.fetchQuery(options);

    // A token fetch that was in flight while the tab was frozen resolves to
    // every waiter with no expiry check. The cache marks that token stale on
    // arrival, so asking once more mints a new one.
    if (!exchangeTokenIsUsable(exchangeToken.expiresAt)) {
      exchangeToken = await queryClient.fetchQuery(options);
    }

    config.baseURL = exchangeToken.apiUrl;
    config.withCredentials = false;
    config.headers.set('Authorization', `Bearer ${exchangeToken.token}`);
    config.headers.set('X-Exchange-Token', 'true');
  } catch (error) {
    console.error('[exchange-token interceptor] failed to get token', {
      url: config.url,
      tenantId,
      err: error,
    });
    throw new ExchangeTokenFetchError(tenantId, error);
  }

  return config;
}
