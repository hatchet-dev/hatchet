import type { CapabilityCatalog } from '@/lib/api-token-capabilities';
import { cn } from '@/lib/utils';
import { CheckIcon, Cross2Icon } from '@radix-ui/react-icons';

// Granted capabilities come first, by group, then the rest under "Not granted".
export function GrantedCapabilityList({
  catalog,
  granted,
}: {
  catalog: CapabilityCatalog;
  granted: Set<string>;
}) {
  const enabled = groupsWhere(catalog, (name) => granted.has(name));
  const disabled = groupsWhere(catalog, (name) => !granted.has(name));

  return (
    <div className="grid max-h-96 gap-4 overflow-y-auto">
      <CapabilityGroups groups={enabled} granted />
      {disabled.length > 0 && (
        <>
          <h3 className="border-t pt-4 text-sm font-semibold text-muted-foreground">
            Not granted
          </h3>
          <CapabilityGroups groups={disabled} granted={false} />
        </>
      )}
    </div>
  );
}

function groupsWhere(
  catalog: CapabilityCatalog,
  keep: (name: string) => boolean,
): CapabilityCatalog['groups'] {
  return catalog.groups
    .map((group) => ({
      label: group.label,
      capabilities: group.capabilities.filter((c) => keep(c.name)),
    }))
    .filter((group) => group.capabilities.length > 0);
}

function CapabilityGroups({
  groups,
  granted,
}: {
  groups: CapabilityCatalog['groups'];
  granted: boolean;
}) {
  return groups.map((group) => (
    <div key={group.label} className="grid gap-2">
      <h4
        className={cn(
          'text-sm font-semibold',
          !granted && 'text-muted-foreground',
        )}
      >
        {group.label}
      </h4>
      <div className="grid grid-cols-2 gap-x-6 gap-y-1 md:grid-cols-3">
        {group.capabilities.map((capability) => (
          <div
            key={capability.name}
            className={cn(
              'flex items-center gap-2 font-mono text-xs',
              !granted && 'text-muted-foreground opacity-60',
            )}
          >
            {granted ? (
              <CheckIcon className="h-4 w-4 shrink-0 text-green-600 dark:text-green-500" />
            ) : (
              <Cross2Icon className="h-4 w-4 shrink-0" />
            )}
            {capability.name}
          </div>
        ))}
      </div>
    </div>
  ));
}
