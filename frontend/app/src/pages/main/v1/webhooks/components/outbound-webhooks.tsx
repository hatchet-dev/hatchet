import type { OutboundWebhookFormData } from '../hooks/use-outbound-webhooks';
import {
  outboundWebhookFormSchema,
  useOutboundWebhooks,
  useWorkflowsForOutboundWebhooks,
} from '../hooks/use-outbound-webhooks';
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
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from '@/components/v1/ui/select';
import useCanWrite from '@/hooks/use-can-write';
import type { V1OutboundWebhook } from '@/lib/api';
import { V1OutboundWebhookEventType } from '@/lib/api';
import { zodResolver } from '@hookform/resolvers/zod';
import { Trash2 } from 'lucide-react';
import { Controller, useForm } from 'react-hook-form';

export const eventTypeLabels: Record<V1OutboundWebhookEventType, string> = {
  [V1OutboundWebhookEventType.TaskStarted]: 'Task started',
  [V1OutboundWebhookEventType.TaskCompleted]: 'Task completed',
  [V1OutboundWebhookEventType.TaskFailed]: 'Task failed',
  [V1OutboundWebhookEventType.TaskCancelled]: 'Task cancelled',
};

export const OutboundWebhookWorkflowName = ({
  workflowId,
}: {
  workflowId: string;
}) => {
  const workflows = useWorkflowsForOutboundWebhooks();
  const workflow = workflows.find((w) => w.metadata.id === workflowId);

  return <span>{workflow?.name ?? workflowId}</span>;
};

export const DeleteOutboundWebhookButton = ({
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

export const CreateOutboundWebhookModal = ({
  open,
  onClose,
}: {
  open: boolean;
  onClose: () => void;
}) => {
  const { createOutboundWebhook, isCreatePending } = useOutboundWebhooks();
  const workflows = useWorkflowsForOutboundWebhooks();
  const {
    register,
    control,
    handleSubmit,
    reset,
    formState: { errors },
  } = useForm<OutboundWebhookFormData>({
    resolver: zodResolver(outboundWebhookFormSchema),
    defaultValues: {
      name: '',
      workflowId: '',
      destinationUrl: '',
      subscriptions: [],
      signingSecret: '',
    },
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

          <Controller
            control={control}
            name="workflowId"
            render={({ field }) => (
              <div className="space-y-2">
                <Label htmlFor="outbound-workflow">
                  Workflow <span className="text-red-500">*</span>
                </Label>
                <Select value={field.value} onValueChange={field.onChange}>
                  <SelectTrigger id="outbound-workflow">
                    <SelectValue placeholder="Select a workflow" />
                  </SelectTrigger>
                  <SelectContent>
                    {workflows.map((workflow) => (
                      <SelectItem
                        key={workflow.metadata.id}
                        value={workflow.metadata.id}
                      >
                        {workflow.name}
                      </SelectItem>
                    ))}
                  </SelectContent>
                </Select>
                {errors.workflowId && (
                  <p className="text-xs text-red-500">
                    {errors.workflowId.message}
                  </p>
                )}
              </div>
            )}
          />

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

          <div className="space-y-2">
            <Label htmlFor="outbound-signing-secret">
              Signing Secret <span className="text-red-500">*</span>
            </Label>
            <Input
              data-1p-ignore
              id="outbound-signing-secret"
              type="password"
              placeholder="At least 32 characters"
              {...register('signingSecret')}
            />
            {errors.signingSecret && (
              <p className="text-xs text-red-500">
                {errors.signingSecret.message}
              </p>
            )}
            <p className="text-xs text-muted-foreground">
              Each request has an X-Hatchet-Signature header with the
              hex-encoded HMAC-SHA256 of the raw request body, keyed with this
              secret.
            </p>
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
