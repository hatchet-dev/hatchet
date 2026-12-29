import { Button } from '@/components/v1/ui/button';
import { Input } from '@/components/v1/ui/input';
import { Label } from '@/components/v1/ui/label';
import { RadioGroup, RadioGroupCardItem } from '@/components/v1/ui/radio-group';
import { ENVIRONMENT_COLORS, isEnvironmentColor } from '@/lib/environments';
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
      <RadioGroup
        aria-label="Color"
        value={isPaletteColor ? value.toLowerCase() : ''}
        onValueChange={(color) => {
          setHexDraft(color);
          onChange(color);
        }}
        className="flex gap-2"
      >
        {ENVIRONMENT_COLORS.map((option) => (
          <RadioGroupCardItem
            key={option.value}
            value={option.value}
            aria-label={option.label}
            title={option.label}
            style={{ backgroundColor: option.value }}
            className="group flex size-6 items-center justify-center rounded-full border-0 p-0 text-white data-[state=checked]:ring-2 data-[state=checked]:ring-foreground data-[state=checked]:ring-offset-2"
          >
            <CheckIcon
              className="hidden size-3.5 group-data-[state=checked]:block"
              strokeWidth={3}
            />
          </RadioGroupCardItem>
        ))}
      </RadioGroup>

      {showCustom ? (
        <div className="flex items-center gap-2">
          <Label
            htmlFor={hexInputId}
            className="text-xs font-normal text-muted-foreground"
          >
            Custom
          </Label>
          <Input
            type="color"
            aria-label="Pick a custom color"
            value={isEnvironmentColor(hexDraft) ? hexDraft : '#64748b'}
            onChange={(e) => selectCustom(e.target.value)}
            className="h-7 w-9 cursor-pointer p-0.5"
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
        <Button
          variant="link"
          size="xs"
          onClick={() => setShowCustom(true)}
          className="self-start p-0 text-xs text-muted-foreground hover:text-foreground"
        >
          Custom color…
        </Button>
      )}
    </div>
  );
}
