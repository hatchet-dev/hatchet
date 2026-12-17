import type {
  OrganizationBillingStateSubscription,
  SubscriptionPlan,
} from '@/lib/api/generated/control-plane/data-contracts';
import {
  SubscriptionPeriod,
  SubscriptionPlanCode,
} from '@/lib/api/generated/control-plane/data-contracts';
import { isOneOf } from '@/lib/utils';

export function resolveSubscriptionPlanCode(
  subscription: OrganizationBillingStateSubscription | undefined,
  fallback: string | null,
) {
  return subscription?.planCode ?? fallback;
}

export function planCodeBase(planCode?: string | null) {
  return (planCode ?? '').split('_')[0];
}

export function parseSubscriptionPlanCode(planCode: string) {
  const [plan, period] = planCode.split('_');
  if (
    !isOneOf(Object.values(SubscriptionPlanCode), plan) ||
    (period !== undefined &&
      !isOneOf(Object.values(SubscriptionPeriod), period))
  ) {
    return undefined;
  }
  return { plan, period };
}

function isBasePlan(
  planCode: string | null | undefined,
  code: SubscriptionPlanCode,
) {
  return planCodeBase(planCode) === (code as string);
}

export function isPayAsYouGoPlanCode(planCode?: string | null) {
  return isBasePlan(planCode, SubscriptionPlanCode.PayAsYouGo);
}

export function canSelfServePayAsYouGoUpgrade(planCode?: string | null) {
  return (
    isBasePlan(planCode, SubscriptionPlanCode.Free) ||
    isBasePlan(planCode, SubscriptionPlanCode.Developer)
  );
}

export function payAsYouGoPlan(plans?: SubscriptionPlan[]) {
  return plans?.find((plan) => isPayAsYouGoPlanCode(plan.planCode));
}
