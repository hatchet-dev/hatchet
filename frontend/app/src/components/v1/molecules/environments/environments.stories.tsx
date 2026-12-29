import { EnvironmentBadge } from './environment-badge';
import { EnvironmentsList } from './environments-list';
import { TenantEnvironmentPicker } from './tenant-environment-picker';
import type { OrganizationEnvironment } from '@/lib/api/generated/control-plane/data-contracts';
import type { Meta, StoryObj } from '@storybook/react-vite';
import { useState } from 'react';
import { expect, fn, userEvent, within } from 'storybook/test';

const environment = (
  id: string,
  name: string,
  shortName: string,
  color: string,
  position: number,
): OrganizationEnvironment => ({
  metadata: {
    id,
    createdAt: '2026-01-01T00:00:00Z',
    updatedAt: '2026-01-01T00:00:00Z',
  },
  name,
  shortName,
  color,
  position,
});

const environments = [
  environment('env-dev', 'Development', 'DEV', '#22c55e', 0),
  environment('env-stg', 'Staging', 'STG', '#eab308', 1),
  environment('env-qa', 'QA', 'QA', '#6366f1', 2),
  environment('env-prod', 'Production', 'PROD', '#ef4444', 3),
];

const meta = {
  title: 'Molecules/Environments',
  parameters: { layout: 'centered' },
} satisfies Meta;

export default meta;
type Story = StoryObj<typeof meta>;

export const Badges: Story = {
  tags: ['!test'],
  render: () => (
    <div className="flex flex-col gap-2 text-sm">
      {[
        ...environments,
        environment('env-ops', 'Operations', 'OPS', '#f97316', 4),
        environment('env-sbx', 'Sandbox', 'SBX', '#64748b', 5),
        environment('env-custom', 'Preprod', 'PPRD', '#0891b2', 6),
      ].map((env) => (
        <div key={env.metadata.id} className="flex items-center gap-2">
          <EnvironmentBadge environment={env} />
          <span>{env.name}</span>
        </div>
      ))}
      <div className="flex items-center gap-2">
        <EnvironmentBadge />
        <span className="text-muted-foreground">No environment</span>
      </div>
    </div>
  ),
};

const pickerFrame = (children: React.ReactNode) => (
  <div className="w-[380px] rounded-xl border bg-popover p-4 text-popover-foreground shadow-lg">
    {children}
  </div>
);

export const PickerFirstUse: Story = {
  tags: ['!test'],
  render: () =>
    pickerFrame(
      <TenantEnvironmentPicker
        tenantName="payments-prod"
        environments={[]}
        onSelectEnvironment={fn()}
        onCreateEnvironment={fn()}
        onRemoveEnvironment={fn()}
      />,
    ),
};

export const PickerWithCurrent: Story = {
  tags: ['!test'],
  render: () =>
    pickerFrame(
      <TenantEnvironmentPicker
        tenantName="payments-prod"
        environments={environments}
        currentEnvironmentId="env-prod"
        onSelectEnvironment={fn()}
        onCreateEnvironment={fn()}
        onRemoveEnvironment={fn()}
      />,
    ),
};

const onPresetCreate = fn();

export const PickerPresetCreatesEnvironment: Story = {
  render: () =>
    pickerFrame(
      <TenantEnvironmentPicker
        tenantName="payments-prod"
        environments={environments.slice(0, 1)}
        onSelectEnvironment={fn()}
        onCreateEnvironment={onPresetCreate}
        onRemoveEnvironment={fn()}
      />,
    ),
  play: async ({ canvasElement }) => {
    const canvas = within(canvasElement);
    await expect(
      canvas.queryAllByRole('radio', { name: /Development/ }),
    ).toHaveLength(1);
    await userEvent.click(canvas.getByRole('radio', { name: /Production/ }));
    await userEvent.click(canvas.getByRole('button', { name: 'Save' }));
    await expect(onPresetCreate).toHaveBeenCalledWith({
      name: 'Production',
      shortName: 'PROD',
      color: '#ef4444',
    });
  },
};

const onCustomCreate = fn();

export const PickerCustom: Story = {
  render: () =>
    pickerFrame(
      <TenantEnvironmentPicker
        tenantName="payments-prod"
        environments={environments}
        onSelectEnvironment={fn()}
        onCreateEnvironment={onCustomCreate}
        onRemoveEnvironment={fn()}
      />,
    ),
  play: async ({ canvasElement }) => {
    const canvas = within(canvasElement);
    await userEvent.click(canvas.getByRole('button', { name: /Custom/ }));
    await userEvent.type(canvas.getByLabelText('Name'), 'Preprod');
    await expect(canvas.getByLabelText('Label text')).toHaveValue('PREP');
    const shortName = canvas.getByLabelText('Label text');
    await userEvent.clear(shortName);
    await userEvent.type(shortName, 'pprd9');
    await expect(shortName).toHaveValue('PPRD');

    await userEvent.click(
      canvas.getByRole('button', { name: 'Custom color…' }),
    );
    const hex = canvas.getByPlaceholderText('#rrggbb');
    await userEvent.clear(hex);
    await userEvent.type(hex, 'url(/x)');
    await expect(canvas.getByRole('button', { name: 'Save' })).toBeDisabled();
    await userEvent.clear(hex);
    await userEvent.type(hex, '#0891B2');

    await userEvent.click(canvas.getByRole('button', { name: 'Save' }));
    await expect(onCustomCreate).toHaveBeenCalledWith({
      name: 'Preprod',
      shortName: 'PPRD',
      color: '#0891b2',
    });
  },
};

function ListDemo({
  initial,
  canManage,
}: {
  initial: OrganizationEnvironment[];
  canManage: boolean;
}) {
  const [items, setItems] = useState(initial);
  return (
    <div className="w-[640px]">
      <EnvironmentsList
        environments={items}
        canManage={canManage}
        onCreate={async (draft) =>
          setItems((prev) => [
            ...prev,
            environment(
              `env-${prev.length}`,
              draft.name,
              draft.shortName,
              draft.color,
              prev.length,
            ),
          ])
        }
        onUpdate={async (id, draft) =>
          setItems((prev) =>
            prev.map((env) =>
              env.metadata.id === id ? { ...env, ...draft } : env,
            ),
          )
        }
        onDelete={async (id) =>
          setItems((prev) => prev.filter((env) => env.metadata.id !== id))
        }
        onReorder={(ids) =>
          setItems((prev) =>
            ids.flatMap(
              (id) => prev.find((env) => env.metadata.id === id) ?? [],
            ),
          )
        }
      />
    </div>
  );
}

export const SettingsOwner: Story = {
  render: () => <ListDemo initial={environments} canManage />,
  play: async ({ canvasElement }) => {
    const canvas = within(canvasElement);
    await userEvent.click(
      canvas.getByRole('button', { name: 'Move Production up' }),
    );
    const names = within(canvas.getByRole('list', { name: 'Environments' }))
      .getAllByRole('listitem')
      .map((item) => item.textContent);
    await expect(names[2]).toContain('Production');
    await expect(names[3]).toContain('QA');
  },
};

export const SettingsMember: Story = {
  tags: ['!test'],
  render: () => <ListDemo initial={environments} canManage={false} />,
};

export const SettingsEmpty: Story = {
  tags: ['!test'],
  render: () => <ListDemo initial={[]} canManage />,
};
