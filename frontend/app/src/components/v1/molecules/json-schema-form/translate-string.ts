import type { Registry } from '@rjsf/utils';
import { TranslatableString, replaceStringParameters } from '@rjsf/utils';

// The parameterized messages that rjsf renders as markdown. Their parameters
// are field ids, property names, types and file names, which are plain text.
const MARKDOWN_MESSAGES = new Set([
  TranslatableString.InvalidObjectField,
  TranslatableString.UnsupportedFieldWithId,
  TranslatableString.UnsupportedFieldWithReason,
  TranslatableString.UnsupportedFieldWithIdAndReason,
  TranslatableString.FilesInfo,
]);

// Letters and digits have no markdown meaning. Every other character becomes a
// character reference, which markdown displays as that character.
const escapeMarkdown = (text: string) =>
  text.replaceAll(/[^\p{L}\p{N}]/gu, (char) => `&#${char.codePointAt(0)};`);

export const translateString: Registry['translateString'] = (
  message,
  params,
) =>
  MARKDOWN_MESSAGES.has(message)
    ? replaceStringParameters(
        // character references are not decoded inside code spans, so the field
        // id is set in bold
        message.replaceAll('`', '**'),
        params?.map(escapeMarkdown),
      )
    : replaceStringParameters(message, params);
