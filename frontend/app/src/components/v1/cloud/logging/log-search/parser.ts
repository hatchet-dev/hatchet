import type { LogLevel, ParsedLogQuery } from './types';
import { LOG_LEVELS } from './types';
import {
  tokenizeFilterQuery,
  isFilterToken,
} from '@/components/v1/molecules/search-bar-with-filters/filter-query-utils';
import { isOneOf } from '@/lib/utils';

export function parseLogQuery(query: string): ParsedLogQuery {
  const errors: string[] = [];
  const textParts: string[] = [];
  let level: LogLevel | undefined;
  let attempt: number | undefined;
  let workflow: string | undefined;

  for (const token of tokenizeFilterQuery(query)) {
    if (isFilterToken(token)) {
      const { key, value } = token;
      if (key.toLowerCase() === 'level') {
        const normalizedLevel = value.toLowerCase();
        if (isOneOf(LOG_LEVELS, normalizedLevel)) {
          level = normalizedLevel;
        } else {
          errors.push(`Invalid log level: "${value}"`);
        }
      } else if (key.toLowerCase() === 'attempt') {
        const parsedAttempt = Number.parseInt(value, 10);
        if (!Number.isNaN(parsedAttempt) && parsedAttempt > 0) {
          attempt = parsedAttempt;
        } else {
          errors.push(`Invalid attempt number: "${value}"`);
        }
      } else if (key.toLowerCase() === 'workflow') {
        workflow = value;
      } else {
        textParts.push(`${key}:${value}`);
      }
    } else {
      textParts.push(token.text);
    }
  }

  return {
    search: textParts.length > 0 ? textParts.join(' ') : undefined,
    level,
    attempt,
    workflow,
    raw: query,
    isValid: errors.length === 0,
    errors,
  };
}
