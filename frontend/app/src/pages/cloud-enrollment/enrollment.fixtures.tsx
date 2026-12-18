import { UserUniverseProvider } from '@/providers/user-universe';
import type { Decorator } from '@storybook/react-vite';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { useState } from 'react';

export const publicKey = '__79_Pv6-fj39vX08_Lx8O_u7ezr6uno5-bl5OPi4eA';
export const shardName = 'private-cluster';
export const takenShardName = 'existing-cluster';
export const endpoints = {
  apiUrl: 'https://api.private.test',
  grpcHostPort: 'grpc.private.test:7070',
};
export const tenant = '33333333-3333-4333-8333-333333333333';
export const controlPlane = '*/api/v1/control-plane';
export const approvalStory = './?path=/story/cloud-enrollment-cloud--approve';

export const withEnrollment: Decorator = function EnrollmentProviders(Story) {
  const [client] = useState(
    () => new QueryClient({ defaultOptions: { queries: { retry: false } } }),
  );
  return (
    <QueryClientProvider client={client}>
      <UserUniverseProvider>
        <Story />
      </UserUniverseProvider>
    </QueryClientProvider>
  );
};
