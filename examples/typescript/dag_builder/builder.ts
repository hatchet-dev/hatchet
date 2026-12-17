import type { StandaloneTask } from '@hatchet-dev/typescript-sdk/v1';
import { ParentCondition } from '@hatchet-dev/typescript-sdk/v1/conditions/parent-condition';
import { SleepCondition } from '@hatchet-dev/typescript-sdk/v1/conditions/sleep-condition';
import { hatchet } from '../hatchet-client';
import {
  LeadInput,
  checkCrm,
  lookUpCompany,
  notifySales,
  sendFollowUpEmail,
  sendWelcomeEmail,
  updateCrm,
} from './workflow';

// > Define the definition format
export type SkipIf = {
  step: string;
  field: string;
  operator: '<' | '>=';
  value: number;
};

export type StepDefinition = {
  task: string;
  after?: string[];
  delaySeconds?: number;
  skipIf?: SkipIf;
};

export type DagDefinition = {
  customerId: string;
  steps: StepDefinition[];
};

// > Define the first customer's workflow
export const acmeDefinition: DagDefinition = {
  customerId: 'acme',
  steps: [
    { task: lookUpCompany.name },
    {
      task: notifySales.name,
      after: [lookUpCompany.name],
      skipIf: { step: lookUpCompany.name, field: 'employees', operator: '<', value: 1000 },
    },
    {
      task: sendWelcomeEmail.name,
      after: [lookUpCompany.name],
      skipIf: { step: lookUpCompany.name, field: 'employees', operator: '>=', value: 1000 },
    },
    { task: updateCrm.name, after: [notifySales.name, sendWelcomeEmail.name] },
  ],
};

// > Define the second customer's workflow
export const globexDefinition: DagDefinition = {
  customerId: 'globex',
  steps: [
    { task: sendWelcomeEmail.name },
    { task: sendFollowUpEmail.name, after: [sendWelcomeEmail.name], delaySeconds: 2 },
    { task: checkCrm.name },
    {
      task: notifySales.name,
      after: [checkCrm.name],
      skipIf: { step: checkCrm.name, field: 'previousDeals', operator: '<', value: 1 },
    },
  ],
};

// > Build a DAG from a definition
export const stepLibrary: Record<string, StandaloneTask<LeadInput>> = Object.fromEntries(
  [lookUpCompany, checkCrm, notifySales, sendWelcomeEmail, sendFollowUpEmail, updateCrm].map(
    (step) => [step.name, step]
  )
);

function toParentCondition({ step, field, operator, value }: SkipIf) {
  return new ParentCondition(stepLibrary[step], `output.${field} ${operator} ${value}`);
}

export function buildDag(definition: DagDefinition) {
  return hatchet.dynamicDag({
    name: `lead-routing-${definition.customerId}`,
    tasks: definition.steps.map((step) => ({
      task: stepLibrary[step.task],
      parents: step.after?.map((parent) => stepLibrary[parent]),
      waitFor: step.delaySeconds ? new SleepCondition({ seconds: step.delaySeconds }) : undefined,
      skipIf: step.skipIf && toParentCondition(step.skipIf),
    })),
  });
}
