export const ENVIRONMENT_SHORT_NAME_MAX_LENGTH = 4;
export const ENVIRONMENT_NAME_MAX_LENGTH = 64;

export type EnvironmentColorOption = { label: string; value: string };

export const ENVIRONMENT_COLORS: EnvironmentColorOption[] = [
  { label: 'Green', value: '#22c55e' },
  { label: 'Yellow', value: '#eab308' },
  { label: 'Red', value: '#ef4444' },
  { label: 'Orange', value: '#f97316' },
  { label: 'Indigo', value: '#6366f1' },
  { label: 'Slate', value: '#64748b' },
];

export type EnvironmentDraft = {
  name: string;
  shortName: string;
  color: string;
};

export const ENVIRONMENT_PRESETS: EnvironmentDraft[] = [
  { name: 'Development', shortName: 'DEV', color: '#22c55e' },
  { name: 'Staging', shortName: 'STG', color: '#eab308' },
  { name: 'Production', shortName: 'PROD', color: '#ef4444' },
];

const HEX_COLOR = /^#[0-9a-f]{6}$/i;

// Colors end up in inline styles, so only the grammar the API accepts is used.
export function isEnvironmentColor(value: string): boolean {
  return HEX_COLOR.test(value);
}

export function normalizeShortName(value: string): string {
  return value
    .replaceAll(/\s+/g, '')
    .toUpperCase()
    .slice(0, ENVIRONMENT_SHORT_NAME_MAX_LENGTH);
}

export function suggestShortName(name: string): string {
  const preset = ENVIRONMENT_PRESETS.find(
    (p) => p.name.toLowerCase() === name.trim().toLowerCase(),
  );
  if (preset) {
    return preset.shortName;
  }

  const words = name.match(/[\p{L}\p{N}]+/gu) ?? [];
  if (words.length > 1) {
    return normalizeShortName(words.map((word) => word[0]).join(''));
  }
  return normalizeShortName(words[0] ?? '');
}
