import useControlPlane from '@/hooks/use-control-plane.ts';
import api from '@/lib/api';
import { controlPlaneApi } from '@/lib/api/api.ts';
import { useQuery } from '@tanstack/react-query';

function dashboardOrigin(meta: unknown) {
  return meta &&
    typeof meta === 'object' &&
    'cloudFrontendUrl' in meta &&
    typeof meta.cloudFrontendUrl === 'string'
    ? meta.cloudFrontendUrl
    : undefined;
}

export default function useApiMeta({ watchEnrollment = false } = {}) {
  const { isControlPlaneEnabled, isControlPlaneLoading } = useControlPlane();
  const metaQuery = useQuery({
    queryKey: ['metadata:get', isControlPlaneEnabled],
    queryFn: async () =>
      isControlPlaneEnabled
        ? controlPlaneApi.metadataGet()
        : api.metadataGet({ timeout: 15_000 }),
    enabled:
      !isControlPlaneLoading && !(watchEnrollment && isControlPlaneEnabled),
    retry: false,
    staleTime: 1000 * 60,
    refetchOnWindowFocus: watchEnrollment ? 'always' : true,
    refetchInterval: (query) =>
      watchEnrollment && !dashboardOrigin(query.state.data?.data)
        ? 30_000
        : false,
  });

  return {
    meta: metaQuery.data?.data,
    isLoading: isControlPlaneLoading || metaQuery.isLoading,
    cloudFrontendUrl: isControlPlaneEnabled
      ? undefined
      : dashboardOrigin(metaQuery.data?.data),
  };
}
