import { EnvironmentBadge } from './environment-badge';
import { EnvironmentForm, isEnvironmentDraftValid } from './environment-form';
import { Button } from '@/components/v1/ui/button';
import { InlineError } from '@/components/v1/ui/inline-error';
import { Spinner } from '@/components/v1/ui/loading';
import type { OrganizationEnvironment } from '@/lib/api/generated/control-plane/data-contracts';
import type { EnvironmentDraft } from '@/lib/environments';
import { ENVIRONMENT_COLORS, ENVIRONMENT_PRESETS } from '@/lib/environments';
import { cn } from '@/lib/utils';
import { useMemo, useState } from 'react';

type Choice =
  | { kind: 'existing'; id: string }
  | { kind: 'preset'; draft: EnvironmentDraft };

const EMPTY_DRAFT: EnvironmentDraft = {
  name: '',
  shortName: '',
  color: ENVIRONMENT_COLORS[4].value,
};

export interface TenantEnvironmentPickerProps {
  tenantName: string;
  environments: OrganizationEnvironment[];
  currentEnvironmentId?: string;
  isSaving?: boolean;
  errors?: string[];
  initialMode?: 'choose' | 'custom';
  onSelectEnvironment: (environmentId: string) => void;
  onCreateEnvironment: (draft: EnvironmentDraft) => void;
  onRemoveEnvironment: () => void;
}

export function TenantEnvironmentPicker({
  tenantName,
  environments,
  currentEnvironmentId,
  isSaving,
  errors = [],
  initialMode = 'choose',
  onSelectEnvironment,
  onCreateEnvironment,
  onRemoveEnvironment,
}: TenantEnvironmentPickerProps) {
  const [mode, setMode] = useState(initialMode);
  const [draft, setDraft] = useState<EnvironmentDraft>(EMPTY_DRAFT);
  const [choice, setChoice] = useState<Choice | undefined>(() =>
    currentEnvironmentId
      ? { kind: 'existing', id: currentEnvironmentId }
      : undefined,
  );

  const presets = useMemo(() => {
    const taken = new Set(environments.map((env) => env.name.toLowerCase()));
    return ENVIRONMENT_PRESETS.filter(
      (preset) => !taken.has(preset.name.toLowerCase()),
    );
  }, [environments]);

  const isUnchanged =
    choice?.kind === 'existing' && choice.id === currentEnvironmentId;

  const [pendingAction, setPendingAction] = useState<'save' | 'remove'>();

  const remove = () => {
    setPendingAction('remove');
    onRemoveEnvironment();
  };

  const save = () => {
    setPendingAction('save');
    if (mode === 'custom') {
      onCreateEnvironment({ ...draft, name: draft.name.trim() });
      return;
    }
    if (choice?.kind === 'existing') {
      onSelectEnvironment(choice.id);
    } else if (choice?.kind === 'preset') {
      onCreateEnvironment(choice.draft);
    }
  };

  const canSave =
    !isSaving &&
    (mode === 'custom'
      ? isEnvironmentDraftValid(draft)
      : !!choice && !isUnchanged);

  return (
    <div className="flex flex-col gap-4">
      <div className="flex items-baseline gap-2">
        <span className="text-sm font-semibold">
          {mode === 'custom' ? 'New environment for' : 'Label for'}
        </span>
        <span className="min-w-0 truncate font-mono text-xs">{tenantName}</span>
      </div>

      {mode === 'custom' ? (
        <EnvironmentForm
          value={draft}
          onChange={setDraft}
          previewTenantName={tenantName}
        />
      ) : (
        <div
          role="radiogroup"
          aria-label="Environment"
          className="grid grid-cols-2 gap-1.5"
        >
          {environments.map((env) => (
            <EnvironmentOption
              key={env.metadata.id}
              selected={
                choice?.kind === 'existing' && choice.id === env.metadata.id
              }
              onSelect={() =>
                setChoice({ kind: 'existing', id: env.metadata.id })
              }
              environment={env}
            />
          ))}
          {presets.map((preset) => (
            <EnvironmentOption
              key={preset.name}
              selected={
                choice?.kind === 'preset' && choice.draft.name === preset.name
              }
              onSelect={() => setChoice({ kind: 'preset', draft: preset })}
              environment={preset}
            />
          ))}
          <button
            type="button"
            onClick={() => setMode('custom')}
            className="flex items-center gap-2.5 rounded-lg border px-3 py-2.5 text-left text-[12.5px] hover:bg-accent focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring"
          >
            <span className="w-[34px] text-center text-[11px] text-muted-foreground">
              Aa
            </span>
            Custom…
          </button>
        </div>
      )}

      <InlineError errors={errors} />

      <div className="flex justify-end gap-1.5">
        {mode === 'custom' ? (
          <Button
            variant="outline"
            size="sm"
            onClick={() => setMode('choose')}
            disabled={isSaving}
          >
            Back
          </Button>
        ) : (
          currentEnvironmentId && (
            <Button
              variant="outline"
              size="sm"
              onClick={remove}
              disabled={isSaving}
            >
              {isSaving && pendingAction === 'remove' && (
                <Spinner className="mr-1" />
              )}
              Remove label
            </Button>
          )
        )}
        <Button size="sm" onClick={save} disabled={!canSave}>
          {isSaving && pendingAction === 'save' && <Spinner className="mr-1" />}
          Save
        </Button>
      </div>
    </div>
  );
}

function EnvironmentOption({
  environment,
  selected,
  onSelect,
}: {
  environment: EnvironmentDraft;
  selected: boolean;
  onSelect: () => void;
}) {
  return (
    <button
      type="button"
      role="radio"
      aria-checked={selected}
      onClick={onSelect}
      className={cn(
        'flex min-w-0 items-center gap-2.5 rounded-lg border px-3 py-2.5 text-left text-[12.5px] hover:bg-accent focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring',
        selected && 'border-2 border-foreground px-[11px] py-[9px]',
      )}
    >
      <EnvironmentBadge environment={environment} />
      <span className="min-w-0 truncate">{environment.name}</span>
    </button>
  );
}
