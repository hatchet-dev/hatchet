import { hatchet } from '../hatchet-client';

export type DynamicDagInput = {
  name: string;
};

type DynamicDagOutput = {
  message: string;
};

// > Define standalone tasks
export const dynamicDagGreet = hatchet.task<DynamicDagInput, DynamicDagOutput>({
  name: 'dynamic-dag-greet',
  fn: async (input) => {
    return { message: `Hello, ${input.name}!` };
  },
});

export const dynamicDagShout = hatchet.task<DynamicDagInput, DynamicDagOutput>({
  name: 'dynamic-dag-shout',
  fn: async (_input, ctx) => {
    const greeting = await ctx.parentOutput(dynamicDagGreet);
    return { message: greeting.message.toUpperCase() };
  },
});
// !!

export const dynamicDagSkipped = hatchet.task<DynamicDagInput, DynamicDagOutput>({
  name: 'dynamic-dag-skipped',
  fn: async () => {
    return { message: 'should be skipped' };
  },
});
