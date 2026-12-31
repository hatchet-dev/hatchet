import type { Registry } from '@rjsf/utils';
import { TranslatableString, replaceStringParameters } from '@rjsf/utils';

// The parameterized messages that rjsf renders as markdown.
const MARKDOWN_MESSAGES = new Set([
  TranslatableString.InvalidObjectField,
  TranslatableString.UnsupportedFieldWithId,
  TranslatableString.UnsupportedFieldWithReason,
  TranslatableString.UnsupportedFieldWithIdAndReason,
  TranslatableString.FilesInfo,
]);

const escapeMarkdown = (text: string) =>
  text.replaceAll(/[^\p{L}\p{N}]/gu, (char) => `&#${char.codePointAt(0)};`);

export const translateString: Registry['translateString'] = (
  message,
  params,
) =>
  MARKDOWN_MESSAGES.has(message)
    ? replaceStringParameters(
        // character references are not decoded inside code spans
        message.replaceAll('`', '**'),
        params?.map(escapeMarkdown),
      )
    : replaceStringParameters(message, params);
