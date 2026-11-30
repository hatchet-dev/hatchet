import { customizeValidator } from '@rjsf/validator-ajv8';
import Ajv2020 from 'ajv/dist/2020';
import draft07MetaSchema from 'ajv/dist/refs/json-schema-draft-07.json';

// The SDKs emit draft 2020-12 schemas (zod 4 declares it in `$schema`, and
// pydantic v2 targets it), which the default draft-07 validator cannot
// compile. Schemas that declare draft-07 must still compile too.
const validator = customizeValidator({
  AjvClass: Ajv2020,
  additionalMetaSchemas: [draft07MetaSchema],
});

// A schema that does not compile (an unresolvable `$ref`, say) says nothing
// about the input, so it yields no errors rather than rejecting every value.
const validateFormData = validator.validateFormData.bind(validator);
validator.validateFormData = (formData, schema, ...rest) => {
  const { validationError } = validator.rawValidation(schema, formData);
  if (validationError) {
    console.warn('Skipping validation: input schema does not compile', {
      error: validationError,
    });
    return { errors: [], errorSchema: {} };
  }
  return validateFormData(formData, schema, ...rest);
};

export default validator;
