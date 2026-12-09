import { z } from 'zod';

// The CLI opens this page with these params. `port` and `state` are present
// only when the CLI listens for the token on a local callback; without them the
// page shows the token for pasting.
export const cliAuthorizeSearchSchema = z.object({
  port: z.coerce
    .number()
    .int()
    .min(1024)
    .max(65_535)
    .optional()
    .catch(undefined),
  state: z.coerce
    .string()
    .regex(/^[A-Za-z0-9_-]{16,128}$/)
    .optional()
    .catch(undefined),
  name: z.coerce.string().trim().min(1).max(255).optional().catch(undefined),
  tenant: z.coerce.string().uuid().optional().catch(undefined),
});

export type CliAuthorizeSearch = z.infer<typeof cliAuthorizeSearchSchema>;
