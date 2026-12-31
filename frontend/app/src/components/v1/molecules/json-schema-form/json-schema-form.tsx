import { prepareSchema } from './prepare-schema';
import { templates, widgets } from './templates';
import { translateString } from './translate-string';
import Form from '@rjsf/core';
import type { ErrorTransformer, RJSFSchema } from '@rjsf/utils';
import { getDefaultFormState } from '@rjsf/utils';
import validator from '@rjsf/validator-ajv8';
import { useEffect, useLayoutEffect, useMemo, useRef, useState } from 'react';

const transformErrors: ErrorTransformer = (errors) =>
  errors.map((error) =>
    error.name === 'required' ? { ...error, message: 'Required' } : error,
  );

function formDataMatchesSchema(formData: unknown, schema: RJSFSchema) {
  return validator.validateFormData(formData, schema).errors.length === 0;
}

type JsonSchemaFormProps = {
  schema: object;
  // read once on mount: the form owns its state afterwards
  initialValue: unknown;
  onChange: (value: unknown, matchesSchema: boolean) => void;
};

// Default export so callers can React.lazy() it and keep rjsf and ajv out of
// the main bundle.
export default function JsonSchemaForm({
  schema,
  initialValue,
  onChange,
}: JsonSchemaFormProps) {
  const { schema: rjsfSchema, uiSchema } = useMemo(
    () => prepareSchema(schema),
    [schema],
  );
  const onChangeRef = useRef(onChange);
  useLayoutEffect(() => {
    onChangeRef.current = onChange;
  }, [onChange]);

  const [initialForm] = useState(() => {
    const formData = getDefaultFormState<unknown>(
      validator,
      rjsfSchema,
      initialValue,
      rjsfSchema,
    );
    return {
      formData,
      matchesSchema: formDataMatchesSchema(formData, rjsfSchema),
    };
  });

  // the form displays schema defaults, so report that value rather than
  // leaving the caller with the pre-form input
  useEffect(() => {
    onChangeRef.current(initialForm.formData, initialForm.matchesSchema);
  }, [initialForm]);

  return (
    <Form
      className="rjsf"
      schema={rjsfSchema}
      uiSchema={uiSchema}
      templates={templates}
      widgets={widgets}
      validator={validator}
      transformErrors={transformErrors}
      translateString={translateString}
      formData={initialForm.formData}
      onChange={(e) =>
        onChangeRef.current(
          e.formData,
          formDataMatchesSchema(e.formData, rjsfSchema),
        )
      }
      liveValidate="onChange"
      showErrorList={false}
      noHtml5Validate
    />
  );
}
