import { formatDollars } from './format';
import type { AddOn } from './types';
import { ConfirmDialog } from '@/components/v1/molecules/confirm-dialog';
import { Badge } from '@/components/v1/ui/badge';
import { Button } from '@/components/v1/ui/button';
import { Card, CardHeader, CardTitle } from '@/components/v1/ui/card';
import { Spinner } from '@/components/v1/ui/loading';
import { useState } from 'react';

export interface AddOnsCardProps {
  addOns: AddOn[];
  pendingId?: string;
  onAdd: (id: string) => void;
  onRemove: (id: string) => void;
}

export function AddOnsCard({
  addOns,
  pendingId,
  onAdd,
  onRemove,
}: AddOnsCardProps) {
  const [adding, setAdding] = useState<AddOn | null>(null);
  const [removing, setRemoving] = useState<AddOn | null>(null);

  return (
    <Card
      variant="light"
      className="bg-transparent ring-1 ring-border/50 border-none"
    >
      <CardHeader className="border-b border-border/50 p-4">
        <CardTitle className="font-mono text-xs font-normal uppercase tracking-wider text-muted-foreground">
          Add-ons
        </CardTitle>
      </CardHeader>
      <ul className="divide-y divide-border/50">
        {addOns.map((addOn) => (
          <li
            key={addOn.id}
            className="flex flex-col gap-3 p-4 sm:flex-row sm:items-center sm:justify-between"
          >
            <div className="min-w-0 space-y-1">
              <div className="flex flex-wrap items-center gap-2">
                <span className="text-sm font-medium text-foreground">
                  {addOn.name}
                </span>
                {addOn.isActive ? (
                  <Badge variant="successful">Active</Badge>
                ) : null}
              </div>
              <p className="text-sm text-muted-foreground">
                {addOn.description}
              </p>
            </div>
            <div className="flex shrink-0 items-center gap-3">
              <span className="text-sm tabular-nums text-muted-foreground">
                {formatDollars(addOn.priceCents)}/mo
              </span>
              <AddOnAction
                addOn={addOn}
                pending={pendingId === addOn.id}
                onAdd={() => setAdding(addOn)}
                onRemove={() => setRemoving(addOn)}
              />
            </div>
          </li>
        ))}
      </ul>

      <ConfirmDialog
        isOpen={!!adding}
        title={`Add ${adding?.name ?? 'add-on'}?`}
        description={`You'll be charged ${formatDollars(adding?.priceCents ?? 0)} a month on top of your plan, starting today. You can remove it at any time.`}
        submitLabel="Add add-on"
        submitVariant="default"
        isLoading={false}
        onCancel={() => setAdding(null)}
        onSubmit={() => {
          if (adding) {
            onAdd(adding.id);
          }
          setAdding(null);
        }}
      />

      <ConfirmDialog
        isOpen={!!removing}
        title={`Remove ${removing?.name ?? 'add-on'}?`}
        description="It stays active until the end of the billing period. Audit log history is kept, but new events stop being recorded and the BAA no longer covers new data."
        submitLabel="Remove add-on"
        isLoading={!!removing && pendingId === removing.id}
        onCancel={() => setRemoving(null)}
        onSubmit={() => {
          if (removing) {
            onRemove(removing.id);
          }
          setRemoving(null);
        }}
      />
    </Card>
  );
}

function AddOnAction({
  addOn,
  pending,
  onAdd,
  onRemove,
}: {
  addOn: AddOn;
  pending: boolean;
  onAdd: () => void;
  onRemove: () => void;
}) {
  if (addOn.isActive) {
    return (
      <Button variant="outline" size="sm" onClick={onRemove} disabled={pending}>
        {pending ? <Spinner /> : 'Remove'}
      </Button>
    );
  }

  return (
    <Button size="sm" onClick={onAdd} disabled={pending}>
      {pending ? <Spinner /> : 'Add'}
    </Button>
  );
}
