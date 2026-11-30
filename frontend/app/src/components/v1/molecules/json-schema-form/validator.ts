import { customizeValidator } from '@rjsf/validator-ajv8';
import Ajv2020 from 'ajv/dist/2020';
import draft07MetaSchema from 'ajv/dist/refs/json-schema-draft-07.json';

// The SDKs emit draft 2020-12 schemas (zod 4 declares it in `$schema`, and
// pydantic v2 targets it), which the default draft-07 validator cannot
// compile. Schemas that declare draft-07 must still compile too.
export default customizeValidator({
  AjvClass: Ajv2020,
  additionalMetaSchemas: [draft07MetaSchema],
});
