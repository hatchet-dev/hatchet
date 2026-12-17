import type { Tenant } from './api';
import type {
  OrganizationBillingState,
  SubscriptionPlanCode,
} from './api/generated/control-plane/data-contracts';
import { atom } from 'jotai';
import { z } from 'zod';

const getInitialValue = <T>(
  key: string,
  schema: z.ZodType<T, z.ZodTypeDef, unknown>,
  defaultValue?: T,
): T | undefined => {
  try {
    const item = localStorage.getItem(key);
    if (item !== null) {
      const parsed = schema.safeParse(JSON.parse(item));
      if (parsed.success) {
        return parsed.data;
      }
    }
  } catch {
    return defaultValue;
  }
  return defaultValue;
};

const storedTenantSchema = z.object({
  metadata: z.object({ id: z.string() }),
});

export type BillingContext = {
  state: OrganizationBillingState | undefined;
  setPollBilling: (pollBilling: boolean) => void;
  plan: SubscriptionPlanCode;
  hasPaymentMethods: boolean;
  isLoading: boolean;
};

const lastTenantKey = 'lastTenant';

const lastTenantAtomInit = atom(
  getInitialValue(lastTenantKey, storedTenantSchema),
);

export const lastTenantAtom = atom(
  (get) => get(lastTenantAtomInit),
  (_get, set, newVal: Tenant | undefined) => {
    set(lastTenantAtomInit, newVal);

    if (newVal === undefined) {
      localStorage.removeItem(lastTenantKey);
      return;
    }

    localStorage.setItem(lastTenantKey, JSON.stringify(newVal));
  },
);

const lastWorkerMetricsTimeRange = 'lastWorkerMetricsTimeRange';

const lastWorkerMetricsTimeRangeAtomInit = atom(
  getInitialValue(lastWorkerMetricsTimeRange, z.string(), '1h'),
);

export const lastWorkerMetricsTimeRangeAtom = atom(
  (get) => get(lastWorkerMetricsTimeRangeAtomInit),
  (_get, set, newVal: string) => {
    set(lastWorkerMetricsTimeRangeAtomInit, newVal);
    localStorage.setItem(lastWorkerMetricsTimeRange, JSON.stringify(newVal));
  },
);

export type ViewOptions = 'graph' | 'minimap';

const preferredWorkflowRunViewKey = 'wrView';

const preferredWorkflowRunViewAtomInit = atom(
  getInitialValue(
    preferredWorkflowRunViewKey,
    z.enum(['graph', 'minimap']),
    'minimap',
  ),
);

export const preferredWorkflowRunViewAtom = atom(
  (get) => get(preferredWorkflowRunViewAtomInit),
  (_get, set, newVal: ViewOptions) => {
    set(preferredWorkflowRunViewAtomInit, newVal);
    localStorage.setItem(preferredWorkflowRunViewKey, JSON.stringify(newVal));
  },
);
