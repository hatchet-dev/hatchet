import type { StandaloneTask } from '@hatchet-dev/typescript-sdk/v1';
import { ParentCondition } from '@hatchet-dev/typescript-sdk/v1/conditions/parent-condition';
import { SleepCondition } from '@hatchet-dev/typescript-sdk/v1/conditions/sleep-condition';
import { hatchet } from '../hatchet-client';
import {
  LeadInput,
  checkCrm,
  enrichLead,
  notifySales,
  scoreLead,
  sendFollowUp,
  sendNurtureEmail,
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
  id: string;
  steps: StepDefinition[];
};

// > Write an example definition
export const leadRoutingDefinition: DagDefinition = {
  id: 'customer-123',
  steps: [
    { task: enrichLead.name },
    { task: checkCrm.name },
    { task: scoreLead.name, after: [enrichLead.name, checkCrm.name] },
    {
      task: notifySales.name,
      after: [scoreLead.name],
      skipIf: { step: scoreLead.name, field: 'score', operator: '<', value: 50 },
    },
    { task: sendFollowUp.name, after: [notifySales.name], delaySeconds: 2 },
    {
      task: sendNurtureEmail.name,
      after: [scoreLead.name],
      skipIf: { step: scoreLead.name, field: 'score', operator: '>=', value: 50 },
    },
    { task: updateCrm.name, after: [sendFollowUp.name, sendNurtureEmail.name] },
  ],
};

// > Build a DAG from a definition
export const stepLibrary: Record<string, StandaloneTask<LeadInput>> = Object.fromEntries(
  [enrichLead, checkCrm, scoreLead, notifySales, sendFollowUp, sendNurtureEmail, updateCrm].map(
    (step) => [step.name, step]
  )
);

function toParentCondition({ step, field, operator, value }: SkipIf) {
  return new ParentCondition(stepLibrary[step], `output.${field} ${operator} ${value}`);
}

export function buildDag(definition: DagDefinition) {
  return hatchet.dynamicDag({
    name: `lead-routing-${definition.id}`,
    tasks: definition.steps.map((step) => ({
      task: stepLibrary[step.task],
      parents: step.after?.map((parent) => stepLibrary[parent]),
      waitFor: step.delaySeconds ? new SleepCondition({ seconds: step.delaySeconds }) : undefined,
      skipIf: step.skipIf && toParentCondition(step.skipIf),
    })),
  });
}
