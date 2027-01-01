/* eslint-disable */
/* tslint:disable */
// @ts-nocheck
/*
 * ---------------------------------------------------------------
 * ## THIS FILE WAS GENERATED VIA SWAGGER-TYPESCRIPT-API        ##
 * ##                                                           ##
 * ## AUTHOR: acacode                                           ##
 * ## SOURCE: https://github.com/acacode/swagger-typescript-api ##
 * ---------------------------------------------------------------
 */

export enum TenantMemberRoleType {
  OWNER = "OWNER",
  ADMIN = "ADMIN",
  MEMBER = "MEMBER",
  VIEWER = "VIEWER",
}

export enum AuditLogActorType {
  User = "user",
  ApiKey = "api_key",
}

export enum CouponFrequency {
  Once = "once",
  Recurring = "recurring",
}

export enum ReservationInterval {
  Month = "month",
  Year = "year",
}

/** Both terms commit for 12 months. annual is billed monthly; prepaid_annual is billed once for the year and continues as annual when the year ends. */
export enum ReservationTerm {
  Annual = "annual",
  PrepaidAnnual = "prepaid_annual",
}

export enum SubscriptionStatus {
  Current = "current",
  Upcoming = "upcoming",
  Past = "past",
}

export enum SubscriptionPeriod {
  Monthly = "monthly",
  Yearly = "yearly",
}

export enum SubscriptionPlanCode {
  Free = "free",
  Starter = "starter",
  Growth = "growth",
  Migration = "migration",
  Developer = "developer",
  Team = "team",
  Scale = "scale",
  PayAsYouGo = "pay-as-you-go",
  Dedicated = "dedicated",
}

export enum TenantResource {
  TASK_RUN = "TASK_RUN",
  EVENT = "EVENT",
  WORKER = "WORKER",
  WORKER_SLOT = "WORKER_SLOT",
  CRON = "CRON",
  SCHEDULE = "SCHEDULE",
  INCOMING_WEBHOOK = "INCOMING_WEBHOOK",
}

/** SHARED when the shard is in the general pool; DEDICATED when it is pinned to specific organizations. */
export enum OrganizationAvailableShardClass {
  SHARED = "SHARED",
  DEDICATED = "DEDICATED",
}

export enum OrganizationInviteTenantRole {
  ADMIN = "ADMIN",
  MEMBER = "MEMBER",
  VIEWER = "VIEWER",
}

export enum OrganizationInviteStatus {
  PENDING = "PENDING",
  ACCEPTED = "ACCEPTED",
  REJECTED = "REJECTED",
  EXPIRED = "EXPIRED",
}

export enum ManagementTokenDuration {
  Value30D = "30D",
  Value60D = "60D",
  Value90D = "90D",
}

export enum ShardStatusPageName {
  Cedar = "Cedar",
  Spruce = "Spruce",
  Birch = "Birch",
  Oak = "Oak",
  Eucalyptus = "Eucalyptus",
}

export enum TenantStatusType {
  ACTIVE = "ACTIVE",
  ARCHIVED = "ARCHIVED",
}

export enum OrganizationMemberRoleType {
  OWNER = "OWNER",
  MEMBER = "MEMBER",
}

export enum OrganizationSignupAttribution {
  Search = "search",
  XTwitter = "x_twitter",
  Linkedin = "linkedin",
  HackerNews = "hacker_news",
  Reddit = "reddit",
  Github = "github",
  BlogArticle = "blog_article",
  FriendColleague = "friend_colleague",
  ConferenceEvent = "conference_event",
  AiAssistant = "ai_assistant",
  SearchForAlternative = "search_for_alternative",
  Other = "other",
}

export enum OrganizationOnboardingSDK {
  PYTHON = "PYTHON",
  TYPESCRIPT = "TYPESCRIPT",
  GO = "GO",
  RUBY = "RUBY",
}

export interface APIControlPlaneMetadata {
  /**
   * the inactivity timeout to log out for user sessions in milliseconds
   * @example 3600000
   */
  inactivityLogoutMs?: number;
  auth?: APIMetaAuth;
  /**
   * the Pylon app ID for usepylon.com chat support
   * @example "12345678-1234-1234-1234-123456789012"
   */
  pylonAppId?: string;
  posthog?: APIMetaPosthog;
  /**
   * whether or not users can sign up for this instance
   * @example true
   */
  allowSignup?: boolean;
  /**
   * whether or not users can invite other users to this instance
   * @example true
   */
  allowInvites?: boolean;
  /**
   * whether or not users can create new tenants
   * @example true
   */
  allowCreateTenant?: boolean;
  /**
   * whether or not users can change their password
   * @example true
   */
  allowChangePassword?: boolean;
  /**
   * whether or not observability (trace collection) is enabled on this instance
   * @example false
   */
  observabilityEnabled?: boolean;
  /**
   * whether organization billing APIs are enabled
   * @example false
   */
  canBill?: boolean;
  /**
   * whether organization billing UI should show a maintenance message
   * @example false
   */
  billingMaintenanceMode?: boolean;
  /**
   * the public status page for this instance
   * @example "https://status.hatchet.run"
   */
  statusPageUrl?: string;
}

import type { APIMetaAuth } from '@/lib/api/generated/data-contracts';
export type { APIMetaAuth };

import type { APIMetaPosthog } from '@/lib/api/generated/data-contracts';
export type { APIMetaPosthog };

import type { APIErrors } from '@/lib/api/generated/data-contracts';
export type { APIErrors };

import type { APIError } from '@/lib/api/generated/data-contracts';
export type { APIError };

import type { PaginationResponse } from '@/lib/api/generated/data-contracts';
export type { PaginationResponse };

import type { APIResourceMeta } from '@/lib/api/generated/data-contracts';
export type { APIResourceMeta };

export type ListAPIMetaIntegration = APIMetaIntegration[];

import type { APIMetaIntegration } from '@/lib/api/generated/data-contracts';
export type { APIMetaIntegration };

import type { User } from '@/lib/api/generated/data-contracts';
export type { User };

import type { UserLoginRequest } from '@/lib/api/generated/data-contracts';
export type { UserLoginRequest };

import type { UserChangePasswordRequest } from '@/lib/api/generated/data-contracts';
export type { UserChangePasswordRequest };

import type { UserRegisterRequest } from '@/lib/api/generated/data-contracts';
export type { UserRegisterRequest };

export interface MagicLinkRequest {
  /**
   * The email address that should receive a one-time login link.
   * @format email
   */
  email: string;
}

export interface MagicLinkConfirmRequest {
  /**
   * The single-use login token from the email link.
   * @minLength 1
   * @maxLength 512
   */
  token: string;
}

export interface MagicLinkAccepted {
  /**
   * Always true. The response does not reveal whether an account exists or whether an email was sent.
   * @example true
   */
  accepted: boolean;
  /**
   * Seconds to wait before requesting another link for the same address. The same value is returned for every request.
   * @example 60
   */
  resendCooldownSeconds: number;
}

export interface Organization {
  metadata: APIResourceMeta;
  /** Name of the organization */
  name: string;
  tenants?: OrganizationTenant[];
  members?: OrganizationMember[];
  /**
   * Time of inactivity to force log out a user (ms)
   * @format int64
   */
  inactivity_timeout?: number;
  /** The organization's current subscription. Omitted when the organization has no current subscription. */
  subscription?: OrganizationCurrentSubscription;
}

export interface OrganizationCurrentSubscription {
  metadata: APIResourceMeta;
  /** The plan of the current subscription. */
  plan: SubscriptionPlanCode;
}

export interface OrganizationForUser {
  metadata: APIResourceMeta;
  /** Name of the organization */
  name: string;
  tenants: OrganizationTenant[];
  /** Whether the user is the owner of the organization */
  isOwner: boolean;
}

export interface OrganizationForUserList {
  rows: OrganizationForUser[];
  pagination: PaginationResponse;
  /** Whether this user can create another free organization they would own. */
  canCreateOrganization?: boolean;
}

export interface CreateOrganizationRequest {
  /**
   * Name of the organization
   * @minLength 1
   * @maxLength 256
   */
  name: string;
  /**
   * What the user would like to build with Hatchet
   * @maxLength 1000
   */
  whatToBuild?: string;
  /** Which SDK the user is planning to use */
  sdk?: OrganizationOnboardingSDK;
  /**
   * How the user first heard about Hatchet, every option they selected
   * @maxItems 12
   * @uniqueItems true
   */
  attribution?: OrganizationSignupAttribution[];
  /**
   * Free-text answer when attribution includes "other"
   * @maxLength 500
   */
  attributionOther?: string;
}

export interface UpdateOrganizationRequest {
  /**
   * Name of the organization
   * @minLength 1
   * @maxLength 256
   */
  name?: string;
  /** Inactivity timeout */
  inactivity_timeout?: string;
}

export interface OrganizationMember {
  metadata: APIResourceMeta;
  /** Type/role of the member in the organization */
  role: OrganizationMemberRoleType;
  /**
   * Email of the user
   * @format email
   */
  email: string;
  /** Whether the member has at least one MFA method. Only returned to organization owners. */
  mfaEnabled?: boolean;
}

export interface OrganizationMemberList {
  rows: OrganizationMember[];
  pagination: PaginationResponse;
}

export interface RemoveOrganizationMembersRequest {
  /**
   * Array of user emails to remove from the organization
   * @minItems 1
   */
  emails: string[];
}

export interface UpdateOrganizationMemberRequest {
  /** The new role for the member in the organization */
  role: OrganizationMemberRoleType;
}

export interface OrganizationTenant {
  /**
   * ID of the tenant
   * @format uuid
   */
  id: string;
  /** Name of the tenant */
  name?: string;
  /** Slug of the tenant */
  slug?: string;
  /** Status of the tenant */
  status: TenantStatusType;
  /**
   * The timestamp at which the tenant was archived
   * @format date-time
   */
  archivedAt?: string;
  /** Control-plane deployment location for this tenant. */
  region?: ShardRegionKey;
  /** Display name of the bound self-hosted installation. Use region for tenant placement. */
  shardName?: string;
  /** Name of this tenant's shard on the status page. Only set for shared shards, in the list of the user's organizations. */
  statusPageName?: ShardStatusPageName;
  /** Tags applied to this tenant that control which org members can access it */
  tags?: string[];
}

export interface OrganizationTenantList {
  rows: OrganizationTenant[];
}

export interface CreateNewTenantForOrganizationRequest {
  /** The name of the tenant. */
  name: string;
  /** The slug of the tenant. */
  slug: string;
  /**
   * Optional deployment target. When omitted, the server selects an eligible shard.
   * @example "aws:us-west-2"
   */
  region?: ShardRegionKey;
  /** Optional tags to apply to the tenant. Management tokens can only create tenants with tags that are a subset of the token's own tags. */
  tags?: string[];
}

export interface CreateManagementTokenRequest {
  /** The name of the management token. */
  name: string;
  /** @default "30D" */
  duration?: ManagementTokenDuration;
  /** Optional tags to scope this token to tenants. Tags exist on tenants, not on the organization, its members, or its invites. When set, the token can only access or create tenants whose tags are a non-empty subset of these tags (a tenant tagged "*" is always in scope; a tenant with no tags never is). It cannot update the organization, change or remove members, or delete invites, because those resources have no tags to match against the token. An empty or omitted list grants full access to the organization. */
  tags?: string[];
}

export interface CreateManagementTokenResponse {
  /** The token of the management token. */
  token: string;
}

export interface ManagementToken {
  /**
   * The ID of the management token.
   * @format uuid
   */
  id: string;
  /** The name of the management token. */
  name: string;
  /**
   * The timestamp at which the management token expires
   * @format date-time
   */
  expiresAt?: string;
  /** Tags that scope this token to a subset of tenants. Empty means full org access. */
  tags?: string[];
}

export interface SetTagsRequest {
  /** Full replacement list of tags. Passing an empty array removes all tags. */
  tags: string[];
}

/** Current tags */
export type TagList = string[];

export interface CreateOrganizationSsoDomainRequest {
  /** @format uri */
  ssoDomain: string;
}

export interface ManagementTokenList {
  rows: ManagementToken[];
}

export interface OrganizationInvite {
  metadata: APIResourceMeta;
  /**
   * The ID of the organization
   * @format uuid
   */
  organizationId: string;
  /** The name of the organization */
  organizationName?: string;
  /**
   * The email of the inviter
   * @format email
   */
  inviterEmail: string;
  /**
   * The email of the invitee
   * @format email
   */
  inviteeEmail: string;
  /**
   * The timestamp at which the invite expires
   * @format date-time
   */
  expires: string;
  /** The status of the invite */
  status: OrganizationInviteStatus;
  /** The role of the invitee */
  role: OrganizationMemberRoleType;
  /**
   * Tenants the invitee will join on accept, as manually-added members.
   * Omitted/empty when the invite carries no tenant grants. Tenants deleted
   * or archived since the invite was created are excluded.
   */
  tenants?: OrganizationInviteTenant[];
}

export interface OrganizationInviteList {
  rows: OrganizationInvite[];
}

export interface OrganizationInviteTenant {
  /**
   * The ID of the tenant
   * @format uuid
   */
  tenantId: string;
  /** The tenant role the invitee is granted */
  tenantRole: OrganizationInviteTenantRole;
  /** The name of the tenant */
  tenantName: string;
  /** Whether the invitee can view payloads on this tenant after accepting. Defaults to true. */
  canViewPayloads?: boolean;
}

export interface CreateOrganizationInviteTenant {
  /**
   * The ID of the tenant
   * @format uuid
   */
  tenantId: string;
  /** The tenant role the invitee is granted. Defaults to MEMBER. */
  tenantRole?: OrganizationInviteTenantRole;
  /** Whether the invitee can view payloads on this tenant after accepting. Defaults to true. */
  canViewPayloads?: boolean;
}

export interface CreateOrganizationInviteRequest {
  /**
   * The email of the invitee
   * @format email
   */
  inviteeEmail: string;
  /** The role of the invitee */
  role: OrganizationMemberRoleType;
  /**
   * Tenants the invitee is added to when the invite is accepted, as
   * manually-added members, each with its own role. Each tenant must belong
   * to the organization. Not allowed for OWNER invites (owners get access
   * to all tenants).
   * @maxItems 100
   */
  tenants?: CreateOrganizationInviteTenant[];
  /**
   * User groups (must belong to the organization) the invitee is added to
   * when the invite is accepted. Group tag-sync then grants the matching
   * tenant access. Not allowed for OWNER invites.
   * @maxItems 100
   */
  userGroupIds?: string[];
}

export interface AcceptOrganizationInviteRequest {
  /**
   * The ID of the organization invite
   * @format uuid
   */
  id: string;
}

export interface RejectOrganizationInviteRequest {
  /**
   * The ID of the organization invite
   * @format uuid
   */
  id: string;
}

export interface TransferTenantRequest {
  /**
   * The organization to transfer this tenant to. The caller must be an OWNER of this organization (in addition to being an OWNER of the tenant's current organization).
   * @format uuid
   */
  destinationOrganizationId: string;
}

export interface TenantTransferMemberPreview {
  /** @format uuid */
  userId: string;
  /** @format email */
  email: string;
  name?: string;
  /** The user's current role on the tenant, which is preserved by the transfer */
  tenantRole: TenantMemberRoleType;
}

export interface TenantTransferMemberPreviewList {
  rows: TenantTransferMemberPreview[];
}

import type { TenantMemberRole } from '@/lib/api/generated/data-contracts';
export type { TenantMemberRole };

import type { UserTenantPublic } from '@/lib/api/generated/data-contracts';
export type { UserTenantPublic };

import type { TenantMember } from '@/lib/api/generated/data-contracts';
export type { TenantMember };

import type { TenantMemberList } from '@/lib/api/generated/data-contracts';
export type { TenantMemberList };

import type { UpdateTenantMemberRequest } from '@/lib/api/generated/data-contracts';
export type { UpdateTenantMemberRequest };

export interface UpdateTenantNameRequest {
  /**
   * Display name for the tenant. The slug is unchanged.
   * @minLength 1
   * @maxLength 255
   */
  name: string;
}

export interface TenantName {
  /** The tenant display name after the rename. */
  name: string;
}

import type { TenantInvite } from '@/lib/api/generated/data-contracts';
export type { TenantInvite };

import type { TenantInviteList } from '@/lib/api/generated/data-contracts';
export type { TenantInviteList };

import type { CreateTenantInviteRequest } from '@/lib/api/generated/data-contracts';
export type { CreateTenantInviteRequest };

import type { UpdateTenantInviteRequest } from '@/lib/api/generated/data-contracts';
export type { UpdateTenantInviteRequest };

import type { AcceptInviteRequest as AcceptTenantInviteRequest } from '@/lib/api/generated/data-contracts';
export type { AcceptTenantInviteRequest };

import type { RejectInviteRequest as RejectTenantInviteRequest } from '@/lib/api/generated/data-contracts';
export type { RejectTenantInviteRequest };

export interface UserIncident {
  id: string;
  title: string;
  /** The most severe current status among the shards that host the user's tenants */
  status: "degraded" | "downtime" | "maintenance";
  latestUpdateId: string;
  /** The text of the latest update */
  message: string;
  /**
   * When the latest update was published
   * @format date-time
   */
  updatedAt: string;
  /** The incident's own page on the status page */
  statusPageUrl: string;
}

export interface UserIncidentList {
  rows: UserIncident[];
}

import type { UserTenantMembershipsList } from '@/lib/api/generated/data-contracts';
export type { UserTenantMembershipsList };

export interface TenantExchangeToken {
  /** The signed exchange token for the tenant */
  token: string;
  /** The API URL embedded in the token claims */
  apiUrl: string;
  /**
   * Timestamp at which the token expires
   * @format date-time
   */
  expiresAt: string;
}

export interface APIToken {
  metadata: APIResourceMeta;
  /** The name of the API token */
  name: string;
  /** Whether the token is limited to viewer access over REST and cannot use gRPC */
  readOnly: boolean;
  /**
   * The timestamp at which the token expires
   * @format date-time
   */
  expiresAt: string;
}

export interface APITokenList {
  rows: APIToken[];
  pagination?: PaginationResponse;
}

export interface CreateTenantAPITokenRequest {
  /** The name of the API token */
  name: string;
  /** The duration for which the token should be valid (e.g., "30d", "90d") */
  expiresIn?: string;
  /** Limit the token to viewer access over REST and deny all gRPC calls. Defaults to false. */
  readOnly?: boolean;
}

export interface CreateTenantAPITokenResponse {
  /** The generated API token */
  token: string;
}

export interface OrganizationAvailableShard {
  /** Cloud provider for this deployment target (e.g. aws). */
  provider: string;
  /**
   * Cloud region within the provider (e.g. us-east-1).
   * @pattern ^[a-z0-9-]+$
   * @example "us-east-1"
   */
  region: string;
  /**
   * Bound installation ID for explicit self-hosted placement. Omitted for managed regions.
   * @format uuid
   */
  shardId?: string;
  /**
   * Managed shard discriminator or self-hosted installation display name.
   * @example "shard-foo"
   */
  shardName?: string;
  /** SHARED when the shard is in the general pool; DEDICATED when it is pinned to specific organizations. */
  shardClass: OrganizationAvailableShardClass;
}

export interface OrganizationAvailableShardList {
  rows: OrganizationAvailableShard[];
}

export interface SsoDomain {
  /**
   * @format uri
   * @example "acme.com"
   */
  ssoDomain: string;
  /** @example false */
  verified: boolean;
  /** @format uuid */
  verificationToken: string;
}

export type SsoDomainArray = SsoDomain[];

export interface SsoConfig {
  /** @example false */
  forceSSO: boolean;
}

export interface OrganizationBillingState {
  /** The subscription associated with this policy. */
  currentSubscription: OrganizationBillingStateSubscription;
  /** The upcoming subscription associated with this policy. */
  upcomingSubscription?: OrganizationBillingStateSubscription;
  /** The full subscription history for the organization, most recent first. */
  subscriptionHistory?: OrganizationBillingStateSubscription[];
  /** A list of plans available for the organization. */
  plans: SubscriptionPlan[];
  /** A list of coupons applied to the organization. */
  coupons?: Coupon[];
}

export interface TenantResourceLimit {
  metadata: APIResourceMeta;
  /** The resource associated with this limit. */
  resource: TenantResource;
  /** The limit associated with this limit. */
  limitValue: number;
  /** The alarm value associated with this limit to warn of approaching limit value. */
  alarmValue?: number;
  /** The current value associated with this limit. */
  value: number;
  /** The meter window for the limit. (i.e. 1 day, 1 week, 1 month) */
  window?: string;
  /**
   * The last time the limit was refilled.
   * @format date-time
   */
  lastRefill?: string;
}

export interface OrganizationTenantResourceLimits {
  /**
   * The tenant id.
   * @format uuid
   */
  tenantId: string;
  /** The tenant display name. */
  tenantName: string;
  /** The tenant slug. */
  tenantSlug: string;
  /** Resource limits for the tenant. */
  limits: TenantResourceLimit[];
}

export interface OrganizationTenantResourceLimitsList {
  /** Resource limits grouped by tenant. */
  tenants: OrganizationTenantResourceLimits[];
}

export interface OrganizationPaymentMethod {
  /** The brand of the payment method. */
  brand: string;
  /** The last 4 digits of the card. */
  last4?: string;
  /** The expiration date of the card. */
  expiration?: string;
  /** The description of the payment method. */
  description?: string;
}

export type OrganizationPaymentMethodList = OrganizationPaymentMethod[];

export interface OrganizationCreditBalance {
  /** The Stripe customer balance in cents. Negative means customer credit. */
  balanceCents: number;
  /** ISO currency code for the Stripe customer balance. */
  currency: string;
  /** Human-readable description for the active credit balance, if available. */
  description?: string;
  /**
   * The timestamp at which the current credit balance is scheduled to expire.
   * @format date-time
   */
  expiresAt?: string;
}

export interface OrganizationSubscription {
  /** The plan code associated with the organization subscription. */
  plan: SubscriptionPlanCode;
  /** The period associated with the organization subscription. */
  period?: SubscriptionPeriod;
  /**
   * The start date of the organization subscription.
   * @format date-time
   */
  startedAt: string;
  /**
   * The end date of the organization subscription.
   * @format date-time
   */
  endsAt?: string;
}

export interface OrganizationBillingStateSubscription {
  /** The subscription plan code matching an entry in the available plans list. */
  planCode: string;
  /** The base plan code associated with the organization subscription. */
  plan: SubscriptionPlanCode;
  /** The period associated with the organization subscription. */
  period?: SubscriptionPeriod;
  /** The lifecycle status of the organization subscription. */
  status?: SubscriptionStatus;
  /**
   * The start date of the organization subscription.
   * @format date-time
   */
  startedAt: string;
  /**
   * The end date of the organization subscription.
   * @format date-time
   */
  endsAt?: string;
  reservation?: OrganizationReservation;
}

export interface UpdateOrganizationSubscriptionState {
  /** The plan code associated with the tenant subscription. */
  plan: SubscriptionPlanCode;
  /** The period associated with the organization subscription. */
  period?: SubscriptionPeriod;
  /**
   * The start date of the organization subscription.
   * @format date-time
   */
  startedAt: string;
  /**
   * The end date of the organization subscription.
   * @format date-time
   */
  endsAt?: string;
  reservation?: OrganizationReservation;
}

export interface SubscriptionPlanFeatureDisplay {
  /** Main display text for this feature (e.g. "100,000 task runs"). */
  primaryText: string;
  /** Secondary display text (e.g. "then $10 per 1,000,000 task runs"). */
  secondaryText?: string;
}

export interface SubscriptionPlanFeatureOverage {
  /**
   * Price per billing units of overage usage.
   * @format double
   */
  price: number;
  /**
   * Number of units per price increment.
   * @format int64
   */
  billingUnits: number;
  /** How overage is charged (e.g. "pay_per_use", "prepaid"). */
  usageModel: string;
}

export interface SubscriptionPlanFeature {
  /** The identifier of the feature. */
  featureId: string;
  /** Human-readable name of the feature. */
  name: string;
  /** The type of the feature (e.g. "boolean", "single_use", "continuous_use"). */
  featureType: string;
  /** Whether this feature is part of this plan. False for features added for cross-plan comparison. */
  included: boolean;
  /**
   * The included usage for this feature in the plan.
   * @format int64
   */
  includedUsage: number;
  /** Whether this feature has unlimited usage. */
  unlimited: boolean;
  /** Overage pricing details, if applicable. */
  overage?: SubscriptionPlanFeatureOverage;
  /** Pre-formatted display text for this feature. */
  display?: SubscriptionPlanFeatureDisplay;
}

export interface SubscriptionPlanFeatureGroup {
  /** The name of the feature group (e.g. "Usage", "Infrastructure"). */
  name: string;
  /** The features in this group. */
  features: SubscriptionPlanFeature[];
}

export interface SubscriptionPlan {
  /** The code of the plan. */
  planCode: string;
  /** The name of the plan. */
  name: string;
  /** The description of the plan. */
  description: string;
  /** The price of the plan. */
  amountCents: number;
  /** The period of the plan. */
  period?: SubscriptionPeriod;
  /** Whether this is a legacy plan and is no longer offered to new customers. */
  legacy?: boolean;
  /** The features included in this plan, organized by group. */
  featureGroups?: SubscriptionPlanFeatureGroup[];
}

export interface SubscriptionPlanFreeLimit {
  /** The feature identifier. */
  featureId: string;
  /** Human-readable name of the limit. */
  name: string;
  /**
   * The daily limit value.
   * @format int64
   */
  limit: number;
}

export interface SubscriptionPlanList {
  plans: SubscriptionPlan[];
  /** Abbreviated daily limits for the free plan. */
  freeLimits: SubscriptionPlanFreeLimit[];
  /** Run reservations available on pay-as-you-go. */
  reservations?: ReservationPlan[];
  /** Included usage and overage rates on pay-as-you-go without a reservation. Set when reservations are listed. */
  payAsYouGoRates?: UsageRates;
  /** The smallest reservation offered only through sales. Set when reservations are listed. */
  reservationSalesTier?: ReservationSalesTier;
}

export interface UpdateOrganizationSubscriptionRequest {
  /** The code of the plan. */
  plan: SubscriptionPlanCode;
  /** The period of the plan. */
  period?: SubscriptionPeriod;
}

export interface UpdateOrganizationSubscriptionResponse {
  /** The URL to the checkout page. */
  checkoutUrl?: string;
  currentSubscription?: UpdateOrganizationSubscriptionState;
  upcomingSubscription?: UpdateOrganizationSubscriptionState;
}

export interface OrganizationReservation {
  /**
   * The number of task runs reserved each month.
   * @format int64
   */
  reservedRuns: number;
  term: ReservationTerm;
  /**
   * End of the 12-month term. Leaving or lowering the reservation takes effect on this date. Absent once the term has ended and the reservation continues month to month.
   * @format date-time
   */
  committedUntil?: string;
}

export interface UpdateOrganizationReservationRequest {
  /**
   * The number of task runs to reserve each month. 0 removes the reservation.
   * @format int64
   * @min 0
   */
  reservedRuns: number;
  term?: ReservationTerm;
}

export interface ReservationPlan {
  planCode: string;
  /**
   * The number of task runs reserved each month.
   * @format int64
   */
  reservedRuns: number;
  term: ReservationTerm;
  /**
   * The base price charged each interval, in cents.
   * @format int64
   */
  amountCents: number;
  interval: ReservationInterval;
  runOverage?: SubscriptionPlanFeatureOverage;
  eventOverage?: SubscriptionPlanFeatureOverage;
  /**
   * The number of external events included each month.
   * @format int64
   */
  includedEvents?: number;
}

export interface ReservationPreview {
  /**
   * The amount invoiced when the change is applied, in cents.
   * @format int64
   */
  dueTodayCents: number;
  /**
   * The reservation's base price for each following interval, in cents. 0 without a reservation.
   * @format int64
   */
  recurringCents: number;
  recurringInterval: ReservationInterval;
  /**
   * When the change takes effect.
   * @format date-time
   */
  effectiveAt?: string;
  /**
   * End of the 12-month term after this change. Absent without a reservation.
   * @format date-time
   */
  commitmentEndsAt?: string;
}

export interface UsageRates {
  /**
   * The number of task runs included each month.
   * @format int64
   */
  includedRuns: number;
  /**
   * The number of external events included each month.
   * @format int64
   */
  includedEvents: number;
  runOverage?: SubscriptionPlanFeatureOverage;
  eventOverage?: SubscriptionPlanFeatureOverage;
}

export interface ReservationSalesTier {
  /**
   * The number of task runs reserved each month.
   * @format int64
   */
  reservedRuns: number;
  /**
   * The lowest monthly base price, in cents.
   * @format int64
   */
  fromMonthlyCents: number;
}

export interface CheckoutURLResponse {
  /** The URL to the checkout page. */
  checkoutUrl: string;
}

export interface Coupon {
  /** The name of the coupon. */
  name: string;
  /** The amount off of the coupon. */
  amount_cents?: number;
  /** The amount remaining on the coupon. */
  amount_cents_remaining?: number;
  /** The currency of the coupon. */
  amount_currency?: string;
  /** The frequency of the coupon. */
  frequency: CouponFrequency;
  /** The frequency duration of the coupon. */
  frequency_duration?: number;
  /** The frequency duration remaining of the coupon. */
  frequency_duration_remaining?: number;
  /** The percentage off of the coupon. */
  percent?: number;
}

export interface OrganizationInvoiceLineItemDiscount {
  /** Discount amount in cents. */
  amountOffCents: number;
  /**
   * Percentage discount, when the reward is a percent-off coupon.
   * @format float
   */
  percentOff?: number;
  /** Display name of the applied reward, when available. */
  rewardName?: string;
}

export interface OrganizationInvoiceLineItem {
  /** Plan or feature name to display for this line item. */
  displayName: string;
  /** Detailed description of the line item. */
  description: string;
  /** Amount before discounts and tax, in cents. */
  subtotalCents: number;
  /** Amount after discounts and tax, in cents. */
  totalCents: number;
  /** Autumn plan ID this line item belongs to. */
  planId: string;
  /** Autumn feature ID for usage line items, when present. */
  featureId?: string;
  /**
   * Quantity billed for this line item.
   * @format double
   */
  quantity: number;
  /**
   * Start of the usage or billing period for this line item.
   * @format date-time
   */
  periodStart?: string;
  /**
   * End of the usage or billing period for this line item.
   * @format date-time
   */
  periodEnd?: string;
  /** Discounts applied to this line item. */
  discounts?: OrganizationInvoiceLineItemDiscount[];
}

export interface OrganizationInvoicePreview {
  /** Plan IDs contributing line items to this upcoming invoice. */
  planIds: string[];
  /**
   * When this invoice will be created.
   * @format date-time
   */
  invoiceAt: string;
  /** ISO currency code for the invoice amounts. */
  currency: string;
  /** Total before discounts, in cents. */
  subtotalCents: number;
  /** Total after discounts, in cents. */
  totalCents: number;
  /** Usage accrued in the closing cycle plus recurring charges for the opening cycle. */
  lineItems: OrganizationInvoiceLineItem[];
}

export interface OrganizationInvoice {
  /** Plan IDs included on this invoice. */
  planIds: string[];
  /** Stripe invoice ID. */
  stripeId: string;
  /** Billing processor that owns this invoice. */
  processorType?: string;
  /** Invoice status (paid, open, draft, void, uncollectible). */
  status: string;
  /** Invoice total in cents. */
  totalCents: number;
  /** ISO currency code for the invoice amounts. */
  currency: string;
  /**
   * When the invoice was created.
   * @format date-time
   */
  createdAt: string;
  /** URL to open the hosted invoice page. */
  hostedInvoiceUrl?: string;
}

export interface OrganizationInvoices {
  /** Upcoming invoices for the organization's subscriptions. */
  invoicePreviews: OrganizationInvoicePreview[];
  /** Previously issued invoices, most recent first. */
  invoices: OrganizationInvoice[];
}

export interface OrganizationUsageFeature {
  /** Autumn feature identifier. */
  featureId: string;
  /** Human-readable feature name. */
  name: string;
  /**
   * Usage consumed in the current billing period.
   * @format int64
   */
  usage: number;
  /**
   * Included or granted usage for this feature in the current period.
   * @format int64
   */
  includedUsage: number;
  /** Whether this feature has unlimited usage. */
  unlimited: boolean;
}

export interface OrganizationUsage {
  /** Current-period usage versus included balances, one row per feature. */
  features: OrganizationUsageFeature[];
  /**
   * Start of the current billing period, when known.
   * @format date-time
   */
  periodStart?: string;
  /**
   * End of the current billing period, when known.
   * @format date-time
   */
  periodEnd?: string;
}

export interface OrganizationUsageTimeseriesPoint {
  /**
   * UTC calendar day for this bucket.
   * @format date
   */
  date: string;
  /**
   * Billable task runs on this day.
   * @format int64
   */
  taskRuns: number;
  /**
   * Billable external events on this day.
   * @format int64
   */
  events: number;
  /**
   * Payload bytes of durable stream messages stored on this day.
   * @format int64
   */
  streamPublishedBytes: number;
  /**
   * Payload bytes of durable stream messages sent to subscribers on this day, once per subscriber.
   * @format int64
   */
  streamDeliveredBytes: number;
}

export interface OrganizationUsageTimeseriesTenant {
  /**
   * Tenant identifier.
   * @format uuid
   */
  tenantId: string;
  /** Tenant display name. */
  tenantName: string;
  /** Tenant slug. */
  tenantSlug: string;
  /**
   * Billable task runs for this tenant in the requested window.
   * @format int64
   */
  taskRuns: number;
  /**
   * Billable external events for this tenant in the requested window.
   * @format int64
   */
  events: number;
  /**
   * Payload bytes of durable stream messages this tenant stored in the requested window.
   * @format int64
   */
  streamPublishedBytes: number;
  /**
   * Payload bytes of durable stream messages sent to this tenant's subscribers in the requested window.
   * @format int64
   */
  streamDeliveredBytes: number;
  /**
   * Live cron count on the shard. Omitted when the shard count could not be loaded.
   * @format int64
   */
  crons?: number;
  /**
   * Live pending scheduled-run count on the shard. Omitted when the shard count could not be loaded.
   * @format int64
   */
  scheduledRuns?: number;
  /**
   * Live webhook endpoint count on the shard. Omitted when the shard count could not be loaded.
   * @format int64
   */
  webhooks?: number;
  /** Daily usage for this tenant, including zero days. Same calendar as the organization series. */
  series?: OrganizationUsageTimeseriesPoint[];
}

export interface OrganizationUsageTimeseries {
  /**
   * Inclusive start of the queried window.
   * @format date-time
   */
  start: string;
  /**
   * Exclusive end of the queried window.
   * @format date-time
   */
  end: string;
  /** Organization-wide daily usage, including zero days. */
  series: OrganizationUsageTimeseriesPoint[];
  /** Per-tenant totals for the same window. */
  tenants: OrganizationUsageTimeseriesTenant[];
}

export interface OrganizationEntitlements {
  /** @example false */
  canSSO: boolean;
  /** @example false */
  prometheusMetrics: boolean;
  /** @example false */
  auditLogs: boolean;
  /** @example false */
  selfHostedEnrollment: boolean;
  users: OrganizationResourceLimit;
  tenants: OrganizationResourceLimit;
}

export interface OrganizationResourceLimit {
  /**
   * The maximum number of this resource allowed. -1 when unlimited.
   * @format int64
   * @example 1
   */
  limit: number;
  /**
   * The current number of this resource counted toward the limit.
   * @format int64
   * @example 1
   */
  used: number;
  /**
   * Whether this resource has no limit.
   * @example false
   */
  unlimited: boolean;
  /**
   * Whether another resource of this type can be created or invited.
   * @example false
   */
  canCreate: boolean;
}

/**
 * Managed target as `provider:cloud-region[:shard-name]`. To create on a bound installation, explicitly select `self-hosted:<shard UUID>`.
 * @pattern ^[a-z0-9-]+:[a-z0-9-]+(:[a-z0-9-]+)?$
 * @example "aws:us-west-2"
 */
export type ShardRegionKey = string;

/** Request body for adding existing org members to a specific tenant, bypassing tag matching. */
export interface AddOrgMembersToTenantRequest {
  /** IDs of org members to add to the tenant. */
  memberIds: string[];
  /** Whether the added members can view payloads on this tenant. Defaults to true. */
  canViewPayloads?: boolean;
}

export interface AuditLog {
  /**
   * The ID of the audit log
   * @format uuid
   */
  id: string;
  /**
   * The timestamp at which the audit log was inserted
   * @format date-time
   */
  insertedAt: string;
  /**
   * The ID of the tenant
   * @format uuid
   */
  tenantId: string;
  /** The type of the actor */
  actorType: AuditLogActorType;
  /**
   * The ID of the actor
   * @format uuid
   */
  actorId: string;
  /** The action that was performed */
  action: string;
  /** The correlation ID */
  correlationId?: string;
  /** The ID of the resource */
  resourceId: string;
  /** The type of the resource */
  resourceType: string;
  /** The IP address of the actor */
  ipAddress?: string;
  /** The user agent of the actor */
  userAgent?: string;
}

export interface AuditLogList {
  rows: AuditLog[];
}

export interface UserGroup {
  metadata: APIResourceMeta;
  /** Name of the user group */
  name: string;
  /** Tenant role granted to group members when synced to a matching tenant */
  role: TenantMemberRoleType;
  /** Tags that determine which tenants this group's members can access */
  tags: string[];
  /** Number of organization members in this group */
  memberCount: number;
  /** Whether members of this group can view payloads on tag-synced tenants. Most restrictive matching group wins. Defaults to true. */
  canViewPayloads?: boolean;
}

export type UserGroupList = UserGroup[];

export interface CreateUserGroupRequest {
  /**
   * Name of the user group
   * @minLength 1
   */
  name: string;
  /** Tenant role to grant members when synced to a matching tenant */
  role: TenantMemberRoleType;
  /** Whether members of this group can view payloads on matching tenants. Defaults to true. */
  canViewPayloads?: boolean;
}

export interface UpdateUserGroupRequest {
  /**
   * New name for the user group
   * @minLength 1
   */
  name?: string;
  /** New tenant role to grant members */
  role?: TenantMemberRoleType;
  /** Whether members of this group can view payloads on matching tenants. */
  canViewPayloads?: boolean;
}

export interface UserGroupMemberList {
  rows: OrganizationMember[];
}

export interface AddUserGroupMemberRequest {
  /**
   * The organization member to add to the user group
   * @format uuid
   */
  organizationMemberId: string;
}
