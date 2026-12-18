import { hatchet } from '../hatchet-client';
import {
  checkCrm,
  lookUpCompany,
  notifySales,
  sendFollowUpEmail,
  sendWelcomeEmail,
  updateCrm,
} from './workflow';

async function main() {
  // > Register the step library
  const worker = await hatchet.worker('dag-builder-worker', {
    workflows: [
      lookUpCompany,
      checkCrm,
      notifySales,
      sendWelcomeEmail,
      sendFollowUpEmail,
      updateCrm,
    ],
  });

  await worker.start();
  // !!
}

if (require.main === module) {
  main();
}
