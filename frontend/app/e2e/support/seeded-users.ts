import fs from 'node:fs';
import path from 'node:path';
import { z } from 'zod';

export type SeededUserKey = 'owner' | 'admin' | 'member';

const seededUserSchema = z.object({
  name: z.string(),
  email: z.string(),
  password: z.string(),
  role: z.string(),
  userId: z.string(),
});

const seededUsersSchema = z.object({
  owner: seededUserSchema,
  admin: seededUserSchema,
  member: seededUserSchema,
});

type SeededUser = z.infer<typeof seededUserSchema>;

const SEEDED_USERS_PATH = path.join(
  import.meta.dirname,
  'seeded-users.generated.json',
);

let cachedUsers: Record<SeededUserKey, SeededUser> | undefined;

// Read on first use rather than imported, so isolated tests (and anything else
// that never logs in) can run without a seeded database.
export function seededUser(key: SeededUserKey): SeededUser {
  if (!cachedUsers) {
    if (!fs.existsSync(SEEDED_USERS_PATH)) {
      throw new Error(
        [
          `Missing ${SEEDED_USERS_PATH}.`,
          'Seed the database before running @seeded tests:',
          '  task seed-e2e',
          'or',
          '  SEED_DEVELOPMENT=true bash ./hack/dev/run-go-with-env.sh run ./cmd/hatchet-admin seed-e2e',
        ].join('\n'),
      );
    }

    cachedUsers = seededUsersSchema.parse(
      JSON.parse(fs.readFileSync(SEEDED_USERS_PATH, 'utf8')),
    );
  }

  return cachedUsers![key];
}
