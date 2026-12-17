import type { Tenant } from '@/lib/api/generated/data-contracts';
import type { BillingContext } from '@/lib/atoms';

type EvaluateContext = {
  tenant?: Tenant;
  billing?: BillingContext;
};

export type Evaluate = (
  context: EvaluateContext,
) => [boolean, RejectReason | undefined];

export enum RejectReason {
  BILLING_REQUIRED = 'BILLING_REQUIRED',
  UPGRADE_REQUIRED = 'UPGRADE_REQUIRED',
}
