import { validatorFor } from './validator';
import type { RJSFSchema } from '@rjsf/utils';

// Returns the first way `value` fails `schema`, or undefined when it passes.
// Default export so callers can import() it and keep ajv out of the main
// bundle.
export default function schemaError(
  schema: object,
  value: unknown,
): string | undefined {
  const { errors } = validatorFor(schema).validateFormData(
    value,
    schema as RJSFSchema,
  );
  return errors[0]?.stack;
}
