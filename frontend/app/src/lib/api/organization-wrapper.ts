import { controlPlaneApi } from '@/lib/api/api';
import type {
  AcceptOrganizationInviteRequest,
  AddOrgMembersToTenantRequest,
  CreateManagementTokenRequest,
  CreateOrganizationEnvironmentRequest,
  CreateNewTenantForOrganizationRequest,
  CreateOrganizationInviteRequest,
  CreateOrganizationRequest,
  RejectOrganizationInviteRequest,
  RemoveOrganizationMembersRequest,
  TenantMemberRoleType,
  UpdateOrganizationEnvironmentRequest,
  UpdateOrganizationMemberRequest,
  UpdateOrganizationRequest,
  UpdateUserGroupRequest,
} from '@/lib/api/generated/control-plane/data-contracts';
import { useMemo } from 'react';

export type OrganizationInviteCreateRequest = CreateOrganizationInviteRequest;

// Organizations exist only on the control plane, so nothing here has an OSS
// fallback. Deployments without a control plane never have an organization id
// to call these with; their tenant and user calls go through the OSS API in
// tenant-wrapper.ts and user-wrapper.ts.
export function useOrganizationApi() {
  return useMemo(
    () => ({
      // ── Queries ────────────────────────────────────────────────────────────

      organizationListQuery: () => ({
        queryKey: ['organization:list'] as const,
        queryFn: async () => (await controlPlaneApi.organizationList()).data,
      }),

      organizationGetQuery: (organization: string) => ({
        queryKey: ['organization:get', organization] as const,
        queryFn: async () =>
          (await controlPlaneApi.organizationGet(organization)).data,
      }),

      organizationAvailableShardsQuery: (organization: string) => ({
        queryKey: ['organization:available-shards', organization] as const,
        queryFn: async () =>
          (await controlPlaneApi.organizationListAvailableShards(organization))
            .data,
      }),

      sharedShardsQuery: () => ({
        queryKey: ['shards:list:shared'] as const,
        queryFn: async () => (await controlPlaneApi.shardsListShared()).data,
      }),

      organizationSsoDomainGetQuery: (organization: string) => ({
        queryKey: ['organization:sso_domain:get', organization] as const,
        queryFn: async () =>
          (await controlPlaneApi.ssoDomainList(organization)).data,
      }),

      organizationSsoConfigGetQuery: (organization: string) => ({
        queryKey: ['organization:sso_config:get', organization] as const,
        queryFn: async () =>
          (await controlPlaneApi.ssoConfigGet(organization)).data,
      }),

      organizationEntitlementsGetQuery: (organization: string) => ({
        queryKey: ['organization:entitlements:get', organization] as const,
        queryFn: async () =>
          (await controlPlaneApi.organizationEntitlementsGet(organization))
            .data,
      }),

      managementTokenListQuery: (organization: string) => ({
        queryKey: ['management-tokens:list', organization] as const,
        queryFn: async () =>
          (await controlPlaneApi.managementTokenList(organization)).data,
      }),

      userListOrganizationInvitesQuery: () => ({
        queryKey: ['user:list:organization-invites'] as const,
        queryFn: async () =>
          (await controlPlaneApi.userListOrganizationInvites()).data,
      }),

      organizationInviteListQuery: (organization: string) => ({
        queryKey: ['organization-invites:list', organization] as const,
        queryFn: async () =>
          (await controlPlaneApi.organizationInviteList(organization)).data,
      }),

      // ── Mutations ──────────────────────────────────────────────────────────

      organizationSsoConfigUpdateMutation: (organization: string) => ({
        mutationKey: ['organization:sso_config:update', organization] as const,
        mutationFn: async (forceSSO: boolean) => {
          return (
            await controlPlaneApi.ssoConfigUpdate(organization, { forceSSO })
          ).data;
        },
      }),

      organizationSsoDomainCreateMutation: (organization: string) => ({
        mutationKey: ['organization:sso_domain:create', organization] as const,
        mutationFn: async (ssoDomain: string) => {
          return (
            await controlPlaneApi.ssoDomainCreate(organization, {
              ssoDomain,
            })
          ).data;
        },
      }),

      organizationSsoDomainDeleteMutation: (organization: string) => ({
        mutationKey: ['organization:sso_domain:create', organization] as const,
        mutationFn: async (ssoDomain: string) => {
          return (await controlPlaneApi.ssoDomainDelete(ssoDomain)).data;
        },
      }),

      organizationCreateMutation: () => ({
        mutationKey: ['organization:create'] as const,
        mutationFn: async (data: CreateOrganizationRequest) =>
          (await controlPlaneApi.organizationCreate(data)).data,
      }),

      organizationUpdateMutation: (organization: string) => ({
        mutationKey: ['organization:update', organization] as const,
        mutationFn: async (data: UpdateOrganizationRequest) =>
          (await controlPlaneApi.organizationUpdate(organization, data)).data,
      }),

      organizationArchiveMutation: (organization: string) => ({
        mutationKey: ['organization:archive', organization] as const,
        mutationFn: async () =>
          (await controlPlaneApi.organizationArchive(organization)).data,
      }),

      organizationCreateTenantMutation: (organization: string) => ({
        mutationKey: ['organization:create-tenant', organization] as const,
        mutationFn: async (data: CreateNewTenantForOrganizationRequest) =>
          (await controlPlaneApi.organizationCreateTenant(organization, data))
            .data,
      }),

      organizationTenantDeleteMutation: (organizationTenant: string) => ({
        mutationKey: [
          'organization-tenant:delete',
          organizationTenant,
        ] as const,
        mutationFn: async () =>
          (await controlPlaneApi.organizationTenantDelete(organizationTenant))
            .data,
      }),

      organizationMemberDeleteMutation: (organizationMember: string) => ({
        mutationKey: [
          'organization-member:delete',
          organizationMember,
        ] as const,
        mutationFn: async (data: RemoveOrganizationMembersRequest) =>
          (
            await controlPlaneApi.organizationMemberDelete(
              organizationMember,
              data,
            )
          ).data,
      }),

      organizationMemberUpdateMutation: (organizationMember: string) => ({
        mutationKey: [
          'organization-member:update',
          organizationMember,
        ] as const,
        mutationFn: async (data: UpdateOrganizationMemberRequest) =>
          (
            await controlPlaneApi.organizationMemberUpdate(
              organizationMember,
              data,
            )
          ).data,
      }),

      managementTokenCreateMutation: (organization: string) => ({
        mutationKey: ['management-token:create', organization] as const,
        mutationFn: async (data: CreateManagementTokenRequest) =>
          (await controlPlaneApi.managementTokenCreate(organization, data))
            .data,
      }),

      managementTokenDeleteMutation: (managementToken: string) => ({
        mutationKey: ['management-token:delete', managementToken] as const,
        mutationFn: async () =>
          (await controlPlaneApi.managementTokenDelete(managementToken)).data,
      }),

      organizationInviteAcceptMutation: () => ({
        mutationKey: ['organization-invite:accept'] as const,
        mutationFn: async (data: AcceptOrganizationInviteRequest) =>
          (await controlPlaneApi.organizationInviteAccept(data)).data,
      }),

      organizationInviteRejectMutation: () => ({
        mutationKey: ['organization-invite:reject'] as const,
        mutationFn: async (data: RejectOrganizationInviteRequest) =>
          (await controlPlaneApi.organizationInviteReject(data)).data,
      }),

      organizationInviteCreateMutation: (organization: string) => ({
        mutationKey: ['organization-invite:create', organization] as const,
        mutationFn: async (data: OrganizationInviteCreateRequest) =>
          (await controlPlaneApi.organizationInviteCreate(organization, data))
            .data,
      }),

      organizationInviteDeleteMutation: (organizationInvite: string) => ({
        mutationKey: [
          'organization-invite:delete',
          organizationInvite,
        ] as const,
        mutationFn: async () =>
          (await controlPlaneApi.organizationInviteDelete(organizationInvite))
            .data,
      }),

      tenantTagsGetQuery: (organization: string, tenant: string) => ({
        queryKey: [
          'organization-tenant:list:tags',
          organization,
          tenant,
        ] as const,
        queryFn: async () =>
          (
            await controlPlaneApi.organizationTenantListTags(
              organization,
              tenant,
            )
          ).data,
      }),

      tenantTagsSetMutation: (organization: string, tenant: string) => ({
        mutationKey: [
          'organization-tenant:set:tags',
          organization,
          tenant,
        ] as const,
        mutationFn: async (tags: string[]) =>
          (
            await controlPlaneApi.organizationTenantSetTags(
              organization,
              tenant,
              { tags },
            )
          ).data,
      }),

      // The caller must be an OWNER of both the source and destination
      // organizations -- the transfer happens immediately, there is no
      // separate acceptance step.
      tenantTransferMutation: (organization: string, tenant: string) => ({
        mutationKey: [
          'organization-tenant:transfer',
          organization,
          tenant,
        ] as const,
        mutationFn: async (data: { destinationOrganizationId: string }) =>
          (
            await controlPlaneApi.organizationTenantTransfer(
              organization,
              tenant,
              data,
            )
          ).data,
      }),

      // Lists which of the tenant's current members would be newly added to
      // destinationOrganizationId if the transfer were confirmed right now, so
      // the modal can show that list before the user commits.
      tenantTransferPreviewQuery: (
        organization: string,
        tenant: string,
        destinationOrganizationId: string,
      ) => ({
        queryKey: [
          'organization-tenant:transfer-preview',
          organization,
          tenant,
          destinationOrganizationId,
        ] as const,
        queryFn: async () =>
          (
            await controlPlaneApi.organizationTenantTransferPreview(
              organization,
              tenant,
              { destinationOrganizationId },
            )
          ).data,
      }),

      // ── User Groups ─────────────────────────────────────────────────────────

      userGroupsListQuery: (organization: string) => ({
        queryKey: ['organization:user-groups:list', organization] as const,
        queryFn: async () =>
          (await controlPlaneApi.organizationUserGroupsList(organization)).data,
      }),

      userGroupCreateMutation: (organization: string) => ({
        mutationKey: ['organization:user-groups:create', organization] as const,
        mutationFn: async (data: {
          name: string;
          role: TenantMemberRoleType;
          canViewPayloads?: boolean;
        }) =>
          (
            await controlPlaneApi.organizationUserGroupsCreate(organization, {
              name: data.name,
              role: data.role,
              canViewPayloads: data.canViewPayloads,
            })
          ).data,
      }),

      userGroupGetQuery: (organization: string, userGroup: string) => ({
        queryKey: [
          'organization:user-group:get',
          organization,
          userGroup,
        ] as const,
        queryFn: async () =>
          (
            await controlPlaneApi.organizationUserGroupGet(
              organization,
              userGroup,
            )
          ).data,
      }),

      userGroupUpdateMutation: (organization: string, userGroup: string) => ({
        mutationKey: [
          'organization:user-group:update',
          organization,
          userGroup,
        ] as const,
        mutationFn: async (data: UpdateUserGroupRequest) =>
          (
            await controlPlaneApi.organizationUserGroupUpdate(
              organization,
              userGroup,
              data,
            )
          ).data,
      }),

      userGroupDeleteMutation: (organization: string, userGroup: string) => ({
        mutationKey: [
          'organization:user-group:delete',
          organization,
          userGroup,
        ] as const,
        mutationFn: async () =>
          controlPlaneApi.organizationUserGroupDelete(organization, userGroup),
      }),

      userGroupTagsGetQuery: (organization: string, userGroup: string) => ({
        queryKey: [
          'organization:user-group:tags:get',
          organization,
          userGroup,
        ] as const,
        queryFn: async () =>
          (
            await controlPlaneApi.organizationUserGroupListTags(
              organization,
              userGroup,
            )
          ).data,
      }),

      userGroupTagsSetMutation: (organization: string, userGroup: string) => ({
        mutationKey: [
          'organization:user-group:tags:set',
          organization,
          userGroup,
        ] as const,
        mutationFn: async (tags: string[]) =>
          (
            await controlPlaneApi.organizationUserGroupSetTags(
              organization,
              userGroup,
              { tags },
            )
          ).data,
      }),

      userGroupMembersListQuery: (organization: string, userGroup: string) => ({
        queryKey: [
          'organization:user-group:members:list',
          organization,
          userGroup,
        ] as const,
        queryFn: async () =>
          (
            await controlPlaneApi.organizationUserGroupListMembers(
              organization,
              userGroup,
            )
          ).data,
      }),

      userGroupMemberAddMutation: (
        organization: string,
        userGroup: string,
      ) => ({
        mutationKey: [
          'organization:user-group:members:add',
          organization,
          userGroup,
        ] as const,
        mutationFn: async (organizationMemberId: string) =>
          controlPlaneApi.organizationUserGroupAddMember(
            organization,
            userGroup,
            { organizationMemberId },
          ),
      }),

      userGroupMemberRemoveMutation: (
        organization: string,
        userGroup: string,
      ) => ({
        mutationKey: [
          'organization:user-group:members:remove',
          organization,
          userGroup,
        ] as const,
        mutationFn: async (organizationMemberId: string) =>
          controlPlaneApi.organizationUserGroupRemoveMember(
            organization,
            userGroup,
            organizationMemberId,
          ),
      }),

      organizationTenantMembersAddMutation: (
        organization: string,
        tenant: string,
      ) => ({
        mutationKey: [
          'organization-tenant:members:add',
          organization,
          tenant,
        ] as const,
        mutationFn: async (data: AddOrgMembersToTenantRequest) =>
          (
            await controlPlaneApi.organizationTenantMembersAdd(
              organization,
              tenant,
              data,
            )
          ).data,
      }),

      environmentsListQuery: (organization: string) => ({
        queryKey: ['organization:environments:list', organization] as const,
        queryFn: async () =>
          (await controlPlaneApi.organizationEnvironmentsList(organization))
            .data,
      }),

      environmentCreateMutation: (organization: string) => ({
        mutationKey: [
          'organization:environments:create',
          organization,
        ] as const,
        mutationFn: async (data: CreateOrganizationEnvironmentRequest) =>
          (
            await controlPlaneApi.organizationEnvironmentsCreate(
              organization,
              data,
            )
          ).data,
      }),

      environmentUpdateMutation: (organization: string) => ({
        mutationKey: ['organization:environment:update', organization] as const,
        mutationFn: async ({
          environment,
          data,
        }: {
          environment: string;
          data: UpdateOrganizationEnvironmentRequest;
        }) =>
          (
            await controlPlaneApi.organizationEnvironmentUpdate(
              organization,
              environment,
              data,
            )
          ).data,
      }),

      environmentDeleteMutation: (organization: string) => ({
        mutationKey: ['organization:environment:delete', organization] as const,
        mutationFn: async (environment: string) =>
          (
            await controlPlaneApi.organizationEnvironmentDelete(
              organization,
              environment,
            )
          ).data,
      }),

      environmentsReorderMutation: (organization: string) => ({
        mutationKey: [
          'organization:environments:reorder',
          organization,
        ] as const,
        mutationFn: async (environmentIds: string[]) =>
          (
            await controlPlaneApi.organizationEnvironmentsReorder(
              organization,
              { environmentIds },
            )
          ).data,
      }),

      tenantEnvironmentSetMutation: (organization: string, tenant: string) => ({
        mutationKey: [
          'organization-tenant:set:environment',
          organization,
          tenant,
        ] as const,
        mutationFn: async (environmentId: string | null) =>
          environmentId
            ? (
                await controlPlaneApi.organizationTenantSetEnvironment(
                  organization,
                  tenant,
                  { environmentId },
                )
              ).data
            : (
                await controlPlaneApi.organizationTenantDeleteEnvironment(
                  organization,
                  tenant,
                )
              ).data,
      }),
    }),
    [],
  );
}
