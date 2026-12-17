import { SPAN_STATUSES } from './types';
import type { ParsedTraceQuery, SpanStatus } from './types';
import {
  tokenizeFilterQuery,
  isFilterToken,
} from '@/components/v1/molecules/search-bar-with-filters/filter-query-utils';
import { isOneOf } from '@/lib/utils';

export function parseTraceQuery(query: string): ParsedTraceQuery {
  const errors: string[] = [];
  const textParts: string[] = [];
  const attributes: [string, string][] = [];
  let status: SpanStatus | undefined;
  let spanName: string | undefined;

  for (const token of tokenizeFilterQuery(query)) {
    if (isFilterToken(token)) {
      const { key, value } = token;
      const keyLower = key.toLowerCase();
      if (keyLower === 'status') {
        const normalized = value.toLowerCase();
        if (isOneOf(SPAN_STATUSES, normalized)) {
          status = normalized;
        } else {
          errors.push(`Invalid status: "${value}"`);
        }
      } else if (keyLower === 'name') {
        spanName = value;
      } else {
        attributes.push([key, value]);
      }
    } else {
      textParts.push(token.text);
    }
  }

  return {
    search: textParts.length > 0 ? textParts.join(' ') : undefined,
    status,
    spanName,
    attributes,
    raw: query,
    isValid: errors.length === 0,
    errors,
  };
}
