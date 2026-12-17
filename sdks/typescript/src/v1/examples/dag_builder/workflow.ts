import { hatchet } from '../hatchet-client';

// > Define the step library
export type LeadInput = {
  email: string;
};

export const enrichLead = hatchet.task({
  name: 'enrich-lead',
  fn: async (input: LeadInput) => {
    return { employees: input.email.endsWith('@bigco.com') ? 5000 : 10 };
  },
});

export const checkCrm = hatchet.task({
  name: 'check-crm',
  fn: async (input: LeadInput) => {
    return { previousDeals: input.email.endsWith('@bigco.com') ? 1 : 0 };
  },
});

export const scoreLead = hatchet.task({
  name: 'score-lead',
  fn: async (_input: LeadInput, ctx) => {
    const { employees } = await ctx.parentOutput(enrichLead);
    const { previousDeals } = await ctx.parentOutput(checkCrm);

    return { score: Math.min(Math.floor(employees / 100) + previousDeals * 25, 100) };
  },
});

export const notifySales = hatchet.task({
  name: 'notify-sales',
  fn: async (input: LeadInput) => {
    return { message: `New lead: ${input.email}` };
  },
});

export const sendFollowUp = hatchet.task({
  name: 'send-follow-up',
  fn: async (input: LeadInput) => {
    return { message: `Do you have time for a call, ${input.email}?` };
  },
});

export const sendNurtureEmail = hatchet.task({
  name: 'send-nurture-email',
  fn: async (input: LeadInput) => {
    return { message: `Welcome, ${input.email}!` };
  },
});

export const updateCrm = hatchet.task({
  name: 'update-crm',
  fn: async (_input: LeadInput, ctx) => {
    const followUp = await ctx.parentOutput(sendFollowUp);
    const { message } = 'skipped' in followUp ? await ctx.parentOutput(sendNurtureEmail) : followUp;

    return { lastMessage: message };
  },
});
// !!
