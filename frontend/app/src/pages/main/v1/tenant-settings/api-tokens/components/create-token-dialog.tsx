import { GrantedCapabilityList } from './granted-capability-list';
import { Button } from '@/components/v1/ui/button';
import { Checkbox } from '@/components/v1/ui/checkbox';
import {
  Collapsible,
  CollapsibleContent,
  CollapsibleTrigger,
} from '@/components/v1/ui/collapsible';
import {
  DialogContent,
  DialogHeader,
  DialogTitle,
} from '@/components/v1/ui/dialog';
import { Input } from '@/components/v1/ui/input';
import { Label } from '@/components/v1/ui/label';
import { Spinner } from '@/components/v1/ui/loading';
import { SecretCopier } from '@/components/v1/ui/secret-copier';
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from '@/components/v1/ui/select';
import { useCurrentTenantId } from '@/hooks/use-tenant';
import type { CreateAPITokenRequest } from '@/lib/api';
import { queries } from '@/lib/api';
import type { CapabilityCatalog } from '@/lib/api-token-capabilities';
import {
  buildCatalog,
  grantedCapabilities,
  toRequestedCapabilities,
} from '@/lib/api-token-capabilities';
import { getErrorStatus } from '@/lib/error-utils';
import { cn } from '@/lib/utils';
import { zodResolver } from '@hookform/resolvers/zod';
import { ChevronRightIcon } from '@radix-ui/react-icons';
import { useQuery } from '@tanstack/react-query';
import { addSeconds, format } from 'date-fns';
import { useMemo, useState } from 'react';
import { Controller, useForm } from 'react-hook-form';
import { z } from 'zod';

const DAY_SECONDS = 24 * 60 * 60;

const EXPIRES_IN_OPTS = {
  '7 days': `${7 * DAY_SECONDS}s`,
  '30 days': `${30 * DAY_SECONDS}s`,
  '90 days': `${90 * DAY_SECONDS}s`,
  '1 year': `${365 * DAY_SECONDS}s`,
  '100 years': `${100 * 365 * DAY_SECONDS}s`,
};

function expiresOn(expiresIn: string | undefined): string | undefined {
  const seconds = Number.parseInt(expiresIn ?? '', 10);

  if (Number.isNaN(seconds)) {
    return undefined;
  }

  return format(addSeconds(new Date(), seconds), 'MMMM d, yyyy');
}

function presets(catalog: CapabilityCatalog) {
  return [
    {
      id: 'read',
      label: 'Total read access',
      description: 'Everything a tenant viewer can read.',
      capabilities: catalog.read,
    },
    {
      id: 'write',
      label: 'Total write access',
      description:
        'Running workers, triggering and managing runs, and changing the tenant.',
      capabilities: catalog.write,
    },
  ];
}

const schema = z.object({
  name: z.string().min(1).max(255),
  expiresIn: z.string().optional(),
  capabilities: z.array(z.string()).min(1, 'Select at least one capability'),
});

const unscopedSchema = schema.extend({ capabilities: z.array(z.string()) });

// A scoped form always sends its capabilities, even if they come out empty: the server rejects an
// empty list, whereas omitting it would create a token with every capability.
function toRequest(
  d: z.infer<typeof schema>,
  catalog: CapabilityCatalog,
  scoped: boolean,
): CreateAPITokenRequest {
  if (!scoped) {
    return { name: d.name, expiresIn: d.expiresIn };
  }

  return {
    name: d.name,
    expiresIn: d.expiresIn,
    capabilities: toRequestedCapabilities(d.capabilities, catalog),
  };
}

interface CreateTokenDialogProps {
  className?: string;
  token?: string;
  onSubmit: (opts: CreateAPITokenRequest) => void;
  isLoading: boolean;
  fieldErrors?: Record<string, string>;
}

export function CreateTokenDialog({ token, ...props }: CreateTokenDialogProps) {
  const { tenantId } = useCurrentTenantId();
  const capabilitiesQuery = useQuery(queries.tokens.capabilities(tenantId));
  const catalog = useMemo(
    () =>
      capabilitiesQuery.data
        ? buildCatalog(capabilitiesQuery.data.rows)
        : undefined,
    [capabilitiesQuery.data],
  );

  if (token) {
    return (
      <DialogContent className="max-h-[90dvh] w-fit max-w-[700px] overflow-y-auto">
        <DialogHeader>
          <DialogTitle>Keep it secret, keep it safe</DialogTitle>
        </DialogHeader>
        <p className="text-sm">
          This is the only time we will show you this token. Make sure to copy
          it somewhere safe.
        </p>
        <SecretCopier
          secrets={{ HATCHET_CLIENT_TOKEN: token }}
          className="text-sm"
          maxWidth={'calc(700px - 4rem)'}
          copy
        />
      </DialogContent>
    );
  }

  // React Query keeps the last catalog when a refresh fails, so an open form never loses it.
  if (catalog) {
    return <CreateTokenForm catalog={catalog} scoped {...props} />;
  }

  // Only a shard older than the capabilities endpoint gets the unscoped form, whose tokens hold "all";
  // any other failure must not quietly create an unrestricted token.
  if (getErrorStatus(capabilitiesQuery.error) === 404) {
    return (
      <CreateTokenForm catalog={buildCatalog([])} scoped={false} {...props} />
    );
  }

  if (capabilitiesQuery.isError) {
    return (
      <DialogContent className="max-h-[90dvh] w-fit min-w-[500px] max-w-[80%] overflow-y-auto">
        <DialogHeader>
          <DialogTitle>Create a new API token</DialogTitle>
        </DialogHeader>
        <p className="text-sm text-muted-foreground">
          Could not load the capabilities a token can hold.
        </p>
        <Button
          variant="outline"
          className="w-fit"
          onClick={() => capabilitiesQuery.refetch()}
          disabled={capabilitiesQuery.isFetching}
        >
          Try again
        </Button>
      </DialogContent>
    );
  }

  return (
    <DialogContent className="max-h-[90dvh] w-fit min-w-[500px] max-w-[80%] overflow-y-auto">
      <DialogHeader>
        <DialogTitle>Create a new API token</DialogTitle>
      </DialogHeader>
      <Spinner />
    </DialogContent>
  );
}

function CreateTokenForm({
  className,
  catalog,
  scoped,
  ...props
}: Omit<CreateTokenDialogProps, 'token'> & {
  catalog: CapabilityCatalog;
  scoped: boolean;
}) {
  const {
    register,
    handleSubmit,
    control,
    watch,
    formState: { errors },
  } = useForm<z.infer<typeof schema>>({
    resolver: zodResolver(scoped ? schema : unscopedSchema),
    defaultValues: { capabilities: [], expiresIn: EXPIRES_IN_OPTS['1 year'] },
  });
  const noCapabilities = scoped && watch('capabilities').length === 0;
  const [review, setReview] = useState<z.infer<typeof schema>>();

  // The form stays mounted under the review step, so going back keeps what was entered.
  if (review) {
    return (
      <ReviewCapabilities
        catalog={catalog}
        values={review}
        isLoading={props.isLoading}
        fieldErrors={props.fieldErrors}
        onBack={() => setReview(undefined)}
        onAccept={() => props.onSubmit(toRequest(review, catalog, scoped))}
      />
    );
  }

  const nameError = errors.name?.message?.toString() || props.fieldErrors?.name;
  const capabilitiesError =
    errors.capabilities?.message?.toString() || props.fieldErrors?.capabilities;

  return (
    <DialogContent className="max-h-[90dvh] w-fit min-w-[500px] max-w-[80%] overflow-y-auto">
      <DialogHeader>
        <DialogTitle>Create a new API token</DialogTitle>
      </DialogHeader>
      <div className={cn('grid gap-6', className)}>
        <form
          onSubmit={handleSubmit((d) =>
            scoped
              ? setReview(d)
              : props.onSubmit(toRequest(d, catalog, scoped)),
          )}
        >
          <div className="grid gap-4">
            <div className="grid gap-2">
              <Label htmlFor="api-token-name">Name</Label>
              <Input
                {...register('name')}
                id="api-token-name"
                placeholder="My Token"
                autoCapitalize="none"
                autoCorrect="off"
                disabled={props.isLoading}
              />
              {nameError && (
                <div className="text-sm text-red-500">{nameError}</div>
              )}
            </div>
            <div className="grid gap-2">
              <Label htmlFor="expiresIn">Expires In</Label>
              <Controller
                control={control}
                name="expiresIn"
                render={({ field }) => {
                  return (
                    <Select onValueChange={field.onChange} {...field}>
                      <SelectTrigger id="expiresIn">
                        <SelectValue
                          id="expiresInSelected"
                          placeholder="Select a duration"
                        />
                      </SelectTrigger>
                      <SelectContent>
                        {Object.entries(EXPIRES_IN_OPTS).map(
                          ([label, value]) => (
                            <SelectItem key={value} value={value}>
                              {label}
                              <span className="ml-2 text-muted-foreground">
                                {expiresOn(value)}
                              </span>
                            </SelectItem>
                          ),
                        )}
                      </SelectContent>
                    </Select>
                  );
                }}
              />
            </div>
            {scoped && (
              <Controller
                control={control}
                name="capabilities"
                render={({ field }) => (
                  <CapabilityPicker
                    catalog={catalog}
                    value={field.value}
                    onChange={field.onChange}
                    disabled={props.isLoading}
                  />
                )}
              />
            )}
            {capabilitiesError && (
              <div className="text-sm text-red-500">{capabilitiesError}</div>
            )}
            <Button disabled={props.isLoading || noCapabilities}>
              {props.isLoading && <Spinner />}
              Create token
            </Button>
          </div>
        </form>
      </div>
    </DialogContent>
  );
}

function selectionState(
  names: string[],
  selected: string[],
): boolean | 'indeterminate' {
  const count = names.filter((n) => selected.includes(n)).length;

  if (count === 0) {
    return false;
  }

  return count === names.length ? true : 'indeterminate';
}

function CapabilityPicker({
  catalog,
  value,
  onChange,
  disabled,
}: {
  catalog: CapabilityCatalog;
  value: string[];
  onChange: (capabilities: string[]) => void;
  disabled: boolean;
}) {
  const toggle = (names: string[], on: boolean) =>
    onChange(
      on
        ? [...new Set([...value, ...names])]
        : value.filter((c) => !names.includes(c)),
    );

  return (
    <div className="grid gap-3">
      <Label>Access</Label>
      {presets(catalog).map((preset) => {
        const id = `api-token-preset-${preset.id}`;

        return (
          <div key={preset.id} className="flex items-start gap-2">
            <Checkbox
              id={id}
              checked={selectionState(preset.capabilities, value)}
              onCheckedChange={(checked) =>
                toggle(preset.capabilities, checked === true)
              }
              disabled={disabled}
            />
            <div className="grid gap-1">
              <Label htmlFor={id}>{preset.label}</Label>
              <p className="text-xs text-muted-foreground">
                {preset.description}
              </p>
            </div>
          </div>
        );
      })}
      <div className="grid divide-y rounded-md border">
        {catalog.groups.map((group) => {
          const names = group.capabilities.map((c) => c.name);
          const selectedCount = names.filter((n) => value.includes(n)).length;
          const groupId = `api-token-group-${group.label}`;

          return (
            <Collapsible key={group.label} className="group/section">
              <div className="flex items-center gap-2 px-3 py-2">
                <Checkbox
                  id={groupId}
                  checked={selectionState(names, value)}
                  onCheckedChange={(checked) =>
                    // a partly selected section fills in on the first click
                    toggle(names, checked !== false)
                  }
                  disabled={disabled}
                />
                <CollapsibleTrigger className="flex flex-1 items-center justify-between gap-2 text-left">
                  <span className="text-sm font-semibold">{group.label}</span>
                  <span className="flex items-center gap-1 text-xs text-muted-foreground">
                    {selectedCount} of {names.length}
                    <ChevronRightIcon className="h-4 w-4 transition-transform group-data-[state=open]/section:rotate-90" />
                  </span>
                </CollapsibleTrigger>
              </div>
              <CollapsibleContent className="grid gap-2 px-3 pb-3 pl-9">
                {group.capabilities.map((capability) => {
                  const id = `api-token-capability-${capability.name}`;

                  return (
                    <div
                      key={capability.name}
                      className="flex items-start gap-2"
                    >
                      <Checkbox
                        id={id}
                        className="mt-0.5 h-3 w-3 [&_svg]:h-3 [&_svg]:w-3"
                        checked={value.includes(capability.name)}
                        onCheckedChange={(checked) =>
                          toggle([capability.name], checked === true)
                        }
                        disabled={disabled}
                      />
                      <div className="grid gap-1">
                        <Label htmlFor={id} className="font-mono">
                          {capability.name}
                        </Label>
                        <p className="text-xs text-muted-foreground">
                          {capability.description}
                        </p>
                      </div>
                    </div>
                  );
                })}
              </CollapsibleContent>
            </Collapsible>
          );
        })}
      </div>
    </div>
  );
}

function ReviewCapabilities({
  catalog,
  values,
  isLoading,
  fieldErrors,
  onBack,
  onAccept,
}: {
  catalog: CapabilityCatalog;
  values: z.infer<typeof schema>;
  isLoading: boolean;
  fieldErrors?: Record<string, string>;
  onBack: () => void;
  onAccept: () => void;
}) {
  const granted = grantedCapabilities(values.capabilities, catalog);
  const expiresAt = expiresOn(values.expiresIn);
  const errors = Object.values(fieldErrors ?? {});

  return (
    <DialogContent className="max-h-[90dvh] w-fit min-w-[500px] max-w-[80%] overflow-y-auto">
      <DialogHeader>
        <DialogTitle>Review token access</DialogTitle>
      </DialogHeader>
      <p className="text-sm text-muted-foreground">
        <span className="font-medium text-foreground">{values.name}</span>
        {expiresAt && <> expires on {expiresAt}</>}. It will hold {granted.size}{' '}
        of {catalog.selectable.length} capabilities.
      </p>
      <GrantedCapabilityList catalog={catalog} granted={granted} />
      {errors.length > 0 && (
        <div className="text-sm text-red-500">{errors.join(' ')}</div>
      )}
      <div className="flex justify-end gap-2">
        <Button variant="outline" onClick={onBack} disabled={isLoading}>
          Back
        </Button>
        <Button onClick={onAccept} disabled={isLoading}>
          {isLoading && <Spinner />}
          Accept and create
        </Button>
      </div>
    </DialogContent>
  );
}
