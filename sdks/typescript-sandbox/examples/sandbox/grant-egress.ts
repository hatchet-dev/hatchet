import { hatchet } from '../hatchet-client';

// > Allow the sandbox to reach Hatchet
export async function createRestrictedSandbox(conversationId: string) {
  const [, payload] = hatchet.config.token.split('.');
  const claims = JSON.parse(Buffer.from(payload, 'base64url').toString());
  const [grpcHost] = claims.grpc_broadcast_address.split(':');

  return hatchet.sandbox.create({
    egress: { allow: [grpcHost] },
    grant: { session: { id: conversationId }, workflows: ['tool-*'] },
  });
}
// !!
