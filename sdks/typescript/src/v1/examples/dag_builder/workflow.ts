import { hatchet } from '../hatchet-client';

// > Define the step library
export type LeadInput = {
  email: string;
};

export const lookUpCompany = hatchet.task({
  name: 'look-up-company',
  fn: async (input: LeadInput) => {
    return { employees: input.email.endsWith('@bigco.com') ? 5000 : 10 };
  },
});

export const checkCrm = hatchet.task({
  name: 'check-crm',
  fn: async (input: LeadInput) => {
    return { previousDeals: input.email.endsWith('@smallco.com') ? 2 : 0 };
  },
});

export const notifySales = hatchet.task({
  name: 'notify-sales',
  fn: async (input: LeadInput) => {
    return { message: `New lead: ${input.email}` };
  },
});

export const sendWelcomeEmail = hatchet.task({
  name: 'send-welcome-email',
  fn: async (input: LeadInput) => {
    return { message: `Welcome, ${input.email}!` };
  },
});

export const sendFollowUpEmail = hatchet.task({
  name: 'send-follow-up-email',
  fn: async (input: LeadInput) => {
    return { message: `Any questions, ${input.email}?` };
  },
});

export const updateCrm = hatchet.task({
  name: 'update-crm',
  fn: async (input: LeadInput) => {
    return { email: input.email };
  },
});
// !!
