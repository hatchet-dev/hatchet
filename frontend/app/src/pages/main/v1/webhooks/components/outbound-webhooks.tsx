import type { OutboundWebhookFormData } from '../hooks/use-outbound-webhooks';
import {
  outboundWebhookFormSchema,
  useOutboundWebhooks,
} from '../hooks/use-outbound-webhooks';
import { SimpleTable } from '@/components/v1/molecules/simple-table/simple-table';
import { Badge } from '@/components/v1/ui/badge';
import { Button } from '@/components/v1/ui/button';
import { Checkbox } from '@/components/v1/ui/checkbox';
import {
  Dialog,
  DialogClose,
  DialogContent,
  DialogHeader,
  DialogTitle,
} from '@/components/v1/ui/dialog';
import { Input } from '@/components/v1/ui/input';
import { Label } from '@/components/v1/ui/label';
import { Spinner } from '@/components/v1/ui/loading';
import useCanWrite from '@/hooks/use-can-write';
import type { V1OutboundWebhook } from '@/lib/api';
import { V1OutboundWebhookEventType } from '@/lib/api';
import { zodResolver } from '@hookform/resolvers/zod';
import { Trash2 } from 'lucide-react';
import { Controller, useForm } from 'react-hook-form';

const eventTypeLabels: Record<V1OutboundWebhookEventType, string> = {
  [V1OutboundWebhookEventType.TaskStarted]: 'Task started',
  [V1OutboundWebhookEventType.TaskCompleted]: 'Task completed',
  [V1OutboundWebhookEventType.TaskFailed]: 'Task failed',
  [V1OutboundWebhookEventType.TaskCancelled]: 'Task cancelled',
};

const DeleteOutboundWebhookButton = ({
  webhook,
}: {
  webhook: V1OutboundWebhook;
}) => {
  const canWrite = useCanWrite();
  const { deleteOutboundWebhook, isDeletePending } = useOutboundWebhooks();

  if (!canWrite) {
    return null;
  }

  return (
    <Button
      variant="icon"
      size="sm"
      aria-label={`Delete ${webhook.name}`}
      disabled={isDeletePending}
      onClick={() => deleteOutboundWebhook(webhook.name)}
    >
      <Trash2 className="size-4" />
    </Button>
  );
};

const outboundWebhookColumns = [
  {
    columnLabel: 'Name',
    cellRenderer: (webhook: V1OutboundWebhook) => webhook.name,
  },
  {
    columnLabel: 'Destination URL',
    cellRenderer: (webhook: V1OutboundWebhook) => (
      <code className="break-all rounded bg-muted px-2 py-1 text-xs">
        {webhook.destinationUrl}
      </code>
    ),
  },
  {
    columnLabel: 'Events',
    cellRenderer: (webhook: V1OutboundWebhook) => (
      <div className="flex flex-wrap gap-1">
        {webhook.subscriptions.map((eventType) => (
          <Badge key={eventType} variant="secondary">
            {eventTypeLabels[eventType]}
          </Badge>
        ))}
      </div>
    ),
  },
  {
    columnLabel: 'Actions',
    cellRenderer: (webhook: V1OutboundWebhook) => (
      <DeleteOutboundWebhookButton webhook={webhook} />
    ),
  },
];

export const OutboundWebhooksTable = ({
  webhooks,
}: {
  webhooks: V1OutboundWebhook[];
}) => (
  <SimpleTable
    columns={outboundWebhookColumns}
    data={webhooks}
    rowKey={(webhook) => webhook.name}
  />
);

export const CreateOutboundWebhookModal = ({
  open,
  onClose,
}: {
  open: boolean;
  onClose: () => void;
}) => {
  const { createOutboundWebhook, isCreatePending } = useOutboundWebhooks();
  const {
    register,
    control,
    handleSubmit,
    reset,
    formState: { errors },
  } = useForm<OutboundWebhookFormData>({
    resolver: zodResolver(outboundWebhookFormSchema),
    defaultValues: { name: '', destinationUrl: '', subscriptions: [] },
  });

  const close = () => {
    reset();
    onClose();
  };

  return (
    <Dialog open={open} onOpenChange={(isOpen) => !isOpen && close()}>
      <DialogContent className="max-w-lg">
        <DialogHeader>
          <DialogTitle>Create an outbound webhook</DialogTitle>
        </DialogHeader>

        <form
          onSubmit={handleSubmit((data) =>
            createOutboundWebhook(data, { onSuccess: close }),
          )}
          className="space-y-6"
        >
          <div className="space-y-2">
            <Label htmlFor="outbound-name">
              Webhook Name <span className="text-red-500">*</span>
            </Label>
            <Input
              data-1p-ignore
              id="outbound-name"
              placeholder="test-webhook"
              {...register('name')}
            />
            {errors.name && (
              <p className="text-xs text-red-500">{errors.name.message}</p>
            )}
            <p className="text-xs text-muted-foreground">
              Using the name of an existing outbound webhook overwrites it.
            </p>
          </div>

          <div className="space-y-2">
            <Label htmlFor="destinationUrl">
              Destination URL <span className="text-red-500">*</span>
            </Label>
            <Input
              id="destinationUrl"
              placeholder="https://example.com/hatchet"
              {...register('destinationUrl')}
            />
            {errors.destinationUrl && (
              <p className="text-xs text-red-500">
                {errors.destinationUrl.message}
              </p>
            )}
          </div>

          <Controller
            control={control}
            name="subscriptions"
            render={({ field }) => (
              <div className="space-y-2">
                <Label>
                  Events <span className="text-red-500">*</span>
                </Label>
                {Object.values(V1OutboundWebhookEventType).map((eventType) => (
                  <div key={eventType} className="flex items-center gap-x-2">
                    <Checkbox
                      id={eventType}
                      checked={field.value.includes(eventType)}
                      onCheckedChange={(checked) =>
                        field.onChange(
                          checked
                            ? [...field.value, eventType]
                            : field.value.filter((e) => e !== eventType),
                        )
                      }
                    />
                    <Label htmlFor={eventType} className="font-normal">
                      {eventTypeLabels[eventType]}
                    </Label>
                  </div>
                ))}
                {errors.subscriptions && (
                  <p className="text-xs text-red-500">
                    {errors.subscriptions.message}
                  </p>
                )}
              </div>
            )}
          />

          <div className="flex justify-end gap-3">
            <DialogClose asChild>
              <Button type="button" variant="outline">
                Cancel
              </Button>
            </DialogClose>
            <Button type="submit" disabled={isCreatePending}>
              {isCreatePending && <Spinner />}
              Create Webhook
            </Button>
          </div>
        </form>
      </DialogContent>
    </Dialog>
  );
};
