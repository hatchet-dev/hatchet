import { EnvironmentBadge } from './environment-badge';
import { EnvironmentColorPicker } from './environment-color-picker';
import { Input } from '@/components/v1/ui/input';
import { Label } from '@/components/v1/ui/label';
import type { EnvironmentDraft } from '@/lib/environments';
import {
  ENVIRONMENT_NAME_MAX_LENGTH,
  ENVIRONMENT_SHORT_NAME_MAX_LENGTH,
  isEnvironmentColor,
  normalizeShortName,
  suggestShortName,
} from '@/lib/environments';
import { useId, useState } from 'react';

export function isEnvironmentDraftValid(draft: EnvironmentDraft): boolean {
  return (
    draft.name.trim().length > 0 &&
    draft.shortName.length > 0 &&
    isEnvironmentColor(draft.color)
  );
}

export function EnvironmentForm({
  value,
  onChange,
  previewTenantName,
}: {
  value: EnvironmentDraft;
  onChange: (draft: EnvironmentDraft) => void;
  previewTenantName?: string;
}) {
  const nameId = useId();
  const shortNameId = useId();
  const [shortNameEdited, setShortNameEdited] = useState(
    value.shortName.length > 0,
  );

  return (
    <div className="flex flex-col gap-4">
      <div className="flex flex-col gap-1.5">
        <Label htmlFor={nameId}>Name</Label>
        <Input
          id={nameId}
          value={value.name}
          maxLength={ENVIRONMENT_NAME_MAX_LENGTH}
          placeholder="Preprod"
          autoFocus
          onChange={(e) => {
            const name = e.target.value;
            onChange({
              ...value,
              name,
              shortName: shortNameEdited
                ? value.shortName
                : suggestShortName(name),
            });
          }}
        />
      </div>

      <div className="flex flex-col gap-1.5">
        <Label htmlFor={shortNameId}>Label text</Label>
        <Input
          id={shortNameId}
          value={value.shortName}
          maxLength={ENVIRONMENT_SHORT_NAME_MAX_LENGTH}
          placeholder="PPRD"
          className="w-24 font-mono uppercase"
          onChange={(e) => {
            const shortName = normalizeShortName(e.target.value);
            setShortNameEdited(shortName.length > 0);
            onChange({ ...value, shortName });
          }}
        />
        <span className="text-xs text-muted-foreground">
          Up to {ENVIRONMENT_SHORT_NAME_MAX_LENGTH} characters, shown on tenant
          badges.
        </span>
      </div>

      <div className="flex flex-col gap-1.5">
        <span className="text-sm font-medium leading-none">Color</span>
        <EnvironmentColorPicker
          value={value.color}
          onChange={(color) => onChange({ ...value, color })}
        />
      </div>

      <div className="flex items-center gap-2 rounded-md border bg-muted/40 px-3 py-2 text-sm">
        <span className="text-xs text-muted-foreground">Preview</span>
        <EnvironmentBadge
          environment={{
            name: value.name || 'Environment',
            shortName: value.shortName || '—',
            color: value.color,
          }}
        />
        <span className="truncate font-medium">
          {previewTenantName ?? 'my-tenant'}
        </span>
      </div>
    </div>
  );
}
