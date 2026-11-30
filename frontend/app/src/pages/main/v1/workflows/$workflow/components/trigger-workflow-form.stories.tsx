import type { TriggerWorkflowForm as TriggerWorkflowFormType } from './trigger-workflow-form';
import {
  sessionHandlers,
  STORY_TENANT_ID,
} from '@/pages/main/v1/workflow-runs-v1/components/runs-table.fixtures';
import { AppContextProvider } from '@/providers/app-context';
import { UserUniverseProvider } from '@/providers/user-universe';
import type { Decorator, Meta, StoryObj } from '@storybook/react-vite';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import {
  createMemoryHistory,
  createRootRoute,
  createRoute,
  createRouter,
  RouterProvider,
} from '@tanstack/react-router';
import { http, HttpResponse } from 'msw';
import { lazy, ReactNode, Suspense, useState } from 'react';
import { expect, fn, screen, userEvent, waitFor } from 'storybook/test';

// Page modules form import cycles through the router, which the app always
// loads first. Importing the dialog directly would enter the cycle elsewhere.
const TriggerWorkflowForm = lazy(async () => {
  await import('@/router');
  const { TriggerWorkflowForm } = await import('./trigger-workflow-form');
  return { default: TriggerWorkflowForm };
});

const WORKFLOW_ID = '00000000-0000-4000-8000-000000000200';
const epoch = '2026-01-01T00:00:00Z';
const resourceMeta = (id: string) => ({
  id,
  createdAt: epoch,
  updatedAt: epoch,
});

const inputJsonSchema = {
  type: 'object',
  required: ['name'],
  properties: { name: { type: 'string', minLength: 1 } },
};

// Every trigger endpoint the dialog can dispatch to reports here, so a story
// can assert on whether Submit reached the API.
const dispatched = fn();

// What the TypeScript SDK registers: zod 4's `z.toJSONSchema()` output, which
// declares the draft 2020-12 dialect.
const zodInputJsonSchema = {
  $schema: 'https://json-schema.org/draft/2020-12/schema',
  type: 'object',
  properties: { name: { type: 'string' } },
  required: ['name'],
  additionalProperties: false,
};

function triggerHandlers(schema: object = inputJsonSchema) {
  return [
    ...sessionHandlers(),
    http.get('*/api/v1/workflows/:workflow/versions', () =>
      HttpResponse.json({
        metadata: resourceMeta('00000000-0000-4000-8000-000000000201'),
        version: 'v1',
        order: 1,
        workflowId: WORKFLOW_ID,
        workflow: {
          metadata: resourceMeta(WORKFLOW_ID),
          name: 'greet',
          tenantId: STORY_TENANT_ID,
        },
        inputJsonSchema: schema,
      }),
    ),
    http.post(
      '*/api/v1/stable/tenants/:tenant/workflow-runs/trigger',
      async ({ request }) => {
        dispatched('now', await request.json());
        return HttpResponse.json({}, { status: 500 });
      },
    ),
    http.post(
      '*/api/v1/tenants/:tenant/workflows/:workflow/scheduled',
      async ({ request }) => {
        dispatched('schedule', await request.json());
        return HttpResponse.json({}, { status: 500 });
      },
    ),
    http.post(
      '*/api/v1/tenants/:tenant/workflows/:workflow/crons',
      async ({ request }) => {
        dispatched('cron', await request.json());
        return HttpResponse.json({}, { status: 500 });
      },
    ),
  ];
}

// The dialog reads the tenant from the route and navigates after a trigger,
// so it runs inside a real router on an in-memory history.
function TriggerHarness({ children }: { children: ReactNode }) {
  const [queryClient] = useState(
    () =>
      new QueryClient({
        defaultOptions: { queries: { retry: false } },
      }),
  );
  const [router] = useState(() => {
    const rootRoute = createRootRoute();
    const workflowRoute = createRoute({
      getParentRoute: () => rootRoute,
      path: '/tenants/$tenant/workflows',
      component: () => (
        <UserUniverseProvider>
          <AppContextProvider>{children}</AppContextProvider>
        </UserUniverseProvider>
      ),
    });

    return createRouter({
      routeTree: rootRoute.addChildren([workflowRoute]),
      history: createMemoryHistory({
        initialEntries: [`/tenants/${STORY_TENANT_ID}/workflows`],
      }),
    });
  });

  return (
    <QueryClientProvider client={queryClient}>
      <RouterProvider router={router} />
    </QueryClientProvider>
  );
}

const withTriggerHarness: Decorator = (Story) => (
  <TriggerHarness>
    <Suspense>
      <Story />
    </Suspense>
  </TriggerHarness>
);

const meta = {
  title: 'Pages/Workflows/TriggerWorkflowForm',
  component: TriggerWorkflowForm,
  decorators: [withTriggerHarness],
  args: {
    defaultWorkflowId: WORKFLOW_ID,
    show: true,
    onClose: fn(),
  },
  parameters: {
    msw: { handlers: triggerHandlers() },
  },
  beforeEach: () => {
    dispatched.mockClear();
  },
} satisfies Meta<typeof TriggerWorkflowFormType>;

export default meta;
type Story = StoryObj<typeof meta>;

async function submitEmptyForm() {
  // the first story also pays for loading the router and dialog modules
  await userEvent.click(
    await screen.findByRole('tab', { name: 'Form' }, { timeout: 10_000 }),
  );
  await screen.findByRole('textbox', { name: /name/i });
  await userEvent.click(screen.getByRole('button', { name: 'Submit' }));
}

async function expectBlocked(error: string | RegExp) {
  await waitFor(() => expect(screen.getByText(error)).toBeVisible());
  // An error can show while a request is still in flight, so give a stray
  // dispatch time to reach the handler before asserting there was none.
  await new Promise((resolve) => setTimeout(resolve, 250));
  await expect(dispatched).not.toHaveBeenCalled();
}

async function expectDispatchedNow(input: object) {
  await waitFor(() =>
    expect(dispatched).toHaveBeenCalledWith(
      'now',
      expect.objectContaining({ input }),
    ),
  );
}

export const InvalidFormBlocksRunNow: Story = {
  args: { defaultTimingOption: 'now' },
  play: async () => {
    await submitEmptyForm();
    await expectBlocked('Required');
  },
};

export const InvalidFormBlocksSchedule: Story = {
  args: { defaultTimingOption: 'schedule' },
  play: async () => {
    await submitEmptyForm();
    await expectBlocked('Required');
  },
};

export const InvalidFormBlocksCron: Story = {
  args: { defaultTimingOption: 'cron' },
  play: async () => {
    await submitEmptyForm();
    await expectBlocked('Required');
  },
};

// Submit enables once the selected workflow has loaded.
async function submitWhenReady() {
  const submit = await screen.findByRole(
    'button',
    { name: 'Submit' },
    { timeout: 10_000 },
  );
  await waitFor(() => expect(submit).toBeEnabled(), { timeout: 10_000 });
  await userEvent.click(submit);
}

export const InvalidJsonInputBlocksSubmit: Story = {
  args: { defaultInput: '{"name": ' },
  play: async () => {
    await submitWhenReady();
    await expectBlocked('Input must be valid JSON.');
  },
};

export const InvalidJsonMetadataBlocksSubmit: Story = {
  args: { defaultAddlMeta: '{"env": ' },
  play: async () => {
    await submitWhenReady();
    await expectBlocked('Additional metadata must be valid JSON.');
  },
};

export const SchemaFailingEditorInputBlocksSubmit: Story = {
  args: { defaultInput: '{}' },
  play: async () => {
    await submitWhenReady();
    await expectBlocked(
      "Input does not match the workflow's input schema: must have required property 'name'",
    );
  },
};

export const SchemaValidEditorInputSubmits: Story = {
  args: { defaultInput: '{"name": "valid"}' },
  play: async () => {
    await submitWhenReady();
    await expectDispatchedNow({ name: 'valid' });
  },
};

const zodSchemaParameters = {
  msw: { handlers: triggerHandlers(zodInputJsonSchema) },
};

export const Draft2020EditorInputSubmits: Story = {
  args: { defaultInput: '{"name": "valid"}' },
  parameters: zodSchemaParameters,
  play: async () => {
    await submitWhenReady();
    await expectDispatchedNow({ name: 'valid' });
  },
};

export const Draft2020EditorInputStillValidated: Story = {
  args: { defaultInput: '{}' },
  parameters: zodSchemaParameters,
  play: async () => {
    await submitWhenReady();
    await expectBlocked(
      "Input does not match the workflow's input schema: must have required property 'name'",
    );
  },
};

export const Draft2020FormInputSubmits: Story = {
  parameters: zodSchemaParameters,
  play: async () => {
    await userEvent.click(
      await screen.findByRole('tab', { name: 'Form' }, { timeout: 10_000 }),
    );
    await userEvent.type(
      await screen.findByRole('textbox', { name: /name/i }),
      'valid',
    );
    await userEvent.click(screen.getByRole('button', { name: 'Submit' }));
    await expectDispatchedNow({ name: 'valid' });
  },
};

// zod-to-json-schema and other draft-07 tooling declare that dialect instead.
const draft07Parameters = {
  msw: {
    handlers: triggerHandlers({
      $schema: 'http://json-schema.org/draft-07/schema#',
      ...inputJsonSchema,
    }),
  },
};

export const Draft07EditorInputSubmits: Story = {
  args: { defaultInput: '{"name": "valid"}' },
  parameters: draft07Parameters,
  play: async () => {
    await submitWhenReady();
    await expectDispatchedNow({ name: 'valid' });
  },
};

export const Draft07EditorInputStillValidated: Story = {
  args: { defaultInput: '{}' },
  parameters: draft07Parameters,
  play: async () => {
    await submitWhenReady();
    await expectBlocked(
      "Input does not match the workflow's input schema: must have required property 'name'",
    );
  },
};

export const DoubleClickSubmitsOnce: Story = {
  args: { defaultInput: '{"name": "valid"}' },
  play: async () => {
    const submit = await screen.findByRole(
      'button',
      { name: 'Submit' },
      { timeout: 10_000 },
    );
    await waitFor(() => expect(submit).toBeEnabled(), { timeout: 10_000 });
    await userEvent.dblClick(submit);
    await expectDispatchedNow({ name: 'valid' });
    // give a second request time to land, as in expectBlocked
    await new Promise((resolve) => setTimeout(resolve, 250));
    await expect(dispatched).toHaveBeenCalledTimes(1);
  },
};

// A schema the validator cannot compile says nothing about the input, so it
// must not stop the workflow from being triggered.
export const UncompilableSchemaEditorInputSubmits: Story = {
  args: { defaultInput: '{"name": "valid"}' },
  parameters: {
    msw: {
      handlers: triggerHandlers({
        ...inputJsonSchema,
        properties: {
          ...inputJsonSchema.properties,
          address: { $ref: '#/$defs/Missing' },
        },
      }),
    },
  },
  play: async () => {
    await submitWhenReady();
    await expectDispatchedNow({ name: 'valid' });
  },
};

// Older TypeScript SDKs registered zod-to-json-schema output: draft-07, where
// an `items` array describes a tuple.
export const Draft07TupleInputValidated: Story = {
  args: { defaultInput: '{"pair": [1, "a"]}' },
  parameters: {
    msw: {
      handlers: triggerHandlers({
        $schema: 'http://json-schema.org/draft-07/schema#',
        type: 'object',
        properties: {
          pair: {
            type: 'array',
            items: [{ type: 'string' }, { type: 'number' }],
          },
        },
      }),
    },
  },
  play: async () => {
    await submitWhenReady();
    await expectBlocked(
      "Input does not match the workflow's input schema: .pair.0 must be string",
    );
  },
};

// The mock trigger endpoints answer 500, which the dialog reports as a
// generic error.
export const NewSubmitClearsPreviousErrors: Story = {
  play: async () => {
    await userEvent.click(
      await screen.findByRole('tab', { name: 'Form' }, { timeout: 10_000 }),
    );
    const name = await screen.findByRole('textbox', { name: /name/i });
    await userEvent.type(name, 'valid');
    await userEvent.click(screen.getByRole('button', { name: 'Submit' }));
    await screen.findByText('An internal error occurred.');

    await userEvent.clear(name);
    await userEvent.click(screen.getByRole('button', { name: 'Submit' }));
    await waitFor(() => expect(screen.getByText('Required')).toBeVisible());
    await expect(
      screen.queryByText('An internal error occurred.'),
    ).not.toBeInTheDocument();
  },
};
