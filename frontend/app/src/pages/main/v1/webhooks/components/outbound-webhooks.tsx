import type { OutboundWebhookFormData } from '../hooks/use-outbound-webhooks';
import {
  outboundWebhookFormSchema,
  useOutboundWebhooks,
} from '../hooks/use-outbound-webhooks';
import { buildWebhookAuth } from '../hooks/use-webhooks';
import { AuthMethod } from './auth-method';
import { AuthSetup } from './auth-setup';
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
import {
  V1OutboundWebhookEventType,
  V1WebhookAuthType,
  V1WebhookHMACAlgorithm,
  V1WebhookHMACEncoding,
  V1WebhookSourceName,
} from '@/lib/api';
import { zodResolver } from '@hookform/resolvers/zod';
import { Trash2 } from 'lucide-react';
import { Controller, FormProvider, useForm } from 'react-hook-form';

export const eventTypeLabels: Record<V1OutboundWebhookEventType, string> = {
  [V1OutboundWebhookEventType.TaskStarted]: 'Task started',
  [V1OutboundWebhookEventType.TaskCompleted]: 'Task completed',
  [V1OutboundWebhookEventType.TaskFailed]: 'Task failed',
  [V1OutboundWebhookEventType.TaskCancelled]: 'Task cancelled',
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
  const form = useForm<OutboundWebhookFormData>({
    resolver: zodResolver(outboundWebhookFormSchema),
    defaultValues: {
      name: '',
      destinationUrl: '',
      subscriptions: [],
      authType: V1WebhookAuthType.BASIC,
      algorithm: V1WebhookHMACAlgorithm.SHA256,
      encoding: V1WebhookHMACEncoding.HEX,
    },
  });
  const {
    register,
    control,
    handleSubmit,
    watch,
    setValue,
    reset,
    formState: { errors },
  } = form;
  const authType = watch('authType');

  const close = () => {
    reset();
    onClose();
  };

  return (
    <Dialog open={open} onOpenChange={(isOpen) => !isOpen && close()}>
      <DialogContent className="max-h-[90dvh] max-w-lg overflow-y-auto">
        <DialogHeader>
          <DialogTitle>Create an outbound webhook</DialogTitle>
        </DialogHeader>

        <form
          onSubmit={handleSubmit((data) =>
            createOutboundWebhook(
              {
                name: data.name,
                destinationUrl: data.destinationUrl,
                subscriptions: data.subscriptions,
                ...buildWebhookAuth(data),
              },
              { onSuccess: close },
            ),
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

          <div className="space-y-4">
            <div className="space-y-2">
              <Label htmlFor="outbound-auth-type">Authentication Type</Label>
              <Select
                value={authType}
                onValueChange={(value: V1WebhookAuthType) =>
                  setValue('authType', value)
                }
              >
                <SelectTrigger id="outbound-auth-type">
                  <SelectValue />
                </SelectTrigger>
                <SelectContent>
                  {Object.values(V1WebhookAuthType).map((method) => (
                    <SelectItem key={method} value={method}>
                      <AuthMethod authMethod={method} />
                    </SelectItem>
                  ))}
                </SelectContent>
              </Select>
            </div>
            <FormProvider {...form}>
              <AuthSetup
                authMethod={authType}
                sourceName={V1WebhookSourceName.GENERIC}
              />
            </FormProvider>
            {errors.authType && (
              <p className="text-xs text-red-500">{errors.authType.message}</p>
            )}
          </div>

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
