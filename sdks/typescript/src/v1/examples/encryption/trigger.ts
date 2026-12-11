import { ENCRYPTED_EVENT_KEY, encryptedWorkflow, hatchet } from './worker';

async function main() {
  // > Trigger an encrypted workflow
  const result = await encryptedWorkflow.run({ name: 'Anna Karenina', role: 'protagonist' });

  console.log(result.shout);
  // !!

  // > Push an encrypted event
  await hatchet.events.push(
    ENCRYPTED_EVENT_KEY,
    { name: 'Anna Karenina', role: 'protagonist' },
    { encryptPayload: true }
  );
  // !!
}

if (require.main === module) {
  main()
    .then(() => process.exit(0))
    .catch((error) => {
      console.error('Error:', error);
      process.exit(1);
    });
}
