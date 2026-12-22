import { Input } from '@/components/v1/ui/input';
import { ENVIRONMENT_COLORS, isEnvironmentColor } from '@/lib/environments';
import { cn } from '@/lib/utils';
import { CheckIcon } from '@heroicons/react/24/outline';
import { useId, useState } from 'react';

export function EnvironmentColorPicker({
  value,
  onChange,
}: {
  value: string;
  onChange: (color: string) => void;
}) {
  const hexInputId = useId();
  const isPaletteColor = ENVIRONMENT_COLORS.some(
    (option) => option.value === value.toLowerCase(),
  );
  const [showCustom, setShowCustom] = useState(!isPaletteColor);
  const [hexDraft, setHexDraft] = useState(value);

  const selectCustom = (next: string) => {
    setHexDraft(next);
    onChange(next.toLowerCase());
  };

  return (
    <div className="flex flex-col gap-2">
      <div role="radiogroup" aria-label="Color" className="flex gap-2">
        {ENVIRONMENT_COLORS.map((option) => {
          const selected = option.value === value.toLowerCase();
          return (
            <button
              key={option.value}
              type="button"
              role="radio"
              aria-checked={selected}
              aria-label={option.label}
              title={option.label}
              onClick={() => {
                setHexDraft(option.value);
                onChange(option.value);
              }}
              style={{ backgroundColor: option.value }}
              className={cn(
                'flex size-6 items-center justify-center rounded-full text-white ring-offset-2 ring-offset-background focus-visible:outline-none focus-visible:ring-2 focus-visible:ring-ring',
                selected && 'ring-2 ring-foreground',
              )}
            >
              {selected && <CheckIcon className="size-3.5" strokeWidth={3} />}
            </button>
          );
        })}
      </div>

      {showCustom ? (
        <div className="flex items-center gap-2">
          <label htmlFor={hexInputId} className="text-xs text-muted-foreground">
            Custom
          </label>
          <input
            type="color"
            aria-label="Pick a custom color"
            value={isEnvironmentColor(hexDraft) ? hexDraft : '#64748b'}
            onChange={(e) => selectCustom(e.target.value)}
            className="size-7 cursor-pointer rounded border bg-transparent p-0.5"
          />
          <Input
            id={hexInputId}
            value={hexDraft}
            onChange={(e) => selectCustom(e.target.value.trim())}
            placeholder="#rrggbb"
            maxLength={7}
            aria-invalid={!isEnvironmentColor(hexDraft)}
            className="h-7 w-24 font-mono text-xs"
          />
        </div>
      ) : (
        <button
          type="button"
          onClick={() => setShowCustom(true)}
          className="self-start text-xs text-muted-foreground underline-offset-2 hover:text-foreground hover:underline"
        >
          Custom color…
        </button>
      )}
    </div>
  );
}
