import { useWebhooks } from '../hooks/use-webhooks';
import { EditWebhookModal } from '../index';
import { AuthMethod } from './auth-method';
import {
  DeleteOutboundWebhookButton,
  eventTypeLabels,
  OutboundWebhookWorkflowName,
} from './outbound-webhooks';
import { SourceName } from './source-name';
import { DataTableColumnHeader } from '@/components/v1/molecules/data-table/data-table-column-header';
import { Badge } from '@/components/v1/ui/badge';
import { Button } from '@/components/v1/ui/button';
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuTrigger,
} from '@/components/v1/ui/dropdown-menu';
import useCanWrite from '@/hooks/use-can-write';
import type { V1OutboundWebhook, V1Webhook } from '@/lib/api';
import { copyTextToClipboard } from '@/lib/clipboard';
import { DotsVerticalIcon } from '@radix-ui/react-icons';
import type { ColumnDef } from '@tanstack/react-table';
import {
  ArrowDownLeft,
  ArrowUpRight,
  Check,
  Copy,
  Edit,
  Loader,
  Trash2,
} from 'lucide-react';
import { useState } from 'react';

export const WebhookActionsCell = ({ webhook }: { webhook: V1Webhook }) => {
  const canWrite = useCanWrite();
  const [isDropdownOpen, setIsDropdownOpen] = useState(false);
  const { mutations, createWebhookURL } = useWebhooks(() =>
    setIsDropdownOpen(false),
  );
  const [isCopied, setIsCopied] = useState(false);
  const [isEditModalOpen, setIsEditModalOpen] = useState(false);

  const webhookUrl = createWebhookURL(webhook.name);

  const handleCopy = (url: string) => {
    void copyTextToClipboard(url);
    setIsCopied(true);
    setTimeout(() => setIsCopied(false), 1000);
    setTimeout(() => setIsDropdownOpen(false), 400);
  };

  return (
    <>
      <DropdownMenu open={isDropdownOpen} onOpenChange={setIsDropdownOpen}>
        <DropdownMenuTrigger asChild>
          <Button variant="icon" size="sm">
            <DotsVerticalIcon className="size-4 cursor-pointer text-muted-foreground" />
          </Button>
        </DropdownMenuTrigger>
        <DropdownMenuContent align="end">
          {canWrite && (
            <DropdownMenuItem
              className="flex flex-row gap-x-2"
              onClick={(e) => {
                e.stopPropagation();
                e.preventDefault();
                setIsDropdownOpen(false);
                setIsEditModalOpen(true);
              }}
            >
              <Edit className="size-4" />
              Edit
            </DropdownMenuItem>
          )}
          <DropdownMenuItem
            className="flex flex-row gap-x-2"
            onClick={(e) => {
              e.stopPropagation();
              e.preventDefault();
              handleCopy(webhookUrl);
            }}
          >
            {isCopied ? (
              <Check className="size-4 text-green-600" />
            ) : (
              <Copy className="size-4" />
            )}
            Copy Webhook URL
          </DropdownMenuItem>
          {canWrite && (
            <DropdownMenuItem
              className="flex flex-row gap-x-2"
              onClick={(e) => {
                e.stopPropagation();
                e.preventDefault();
                mutations.deleteWebhook({ webhookName: webhook.name });
              }}
              disabled={mutations.isDeletePending}
            >
              {mutations.isDeletePending ? (
                <Loader className="size-4 animate-spin" />
              ) : (
                <Trash2 className="size-4" />
              )}
              Delete
            </DropdownMenuItem>
          )}
        </DropdownMenuContent>
      </DropdownMenu>
      {canWrite && (
        <EditWebhookModal
          webhook={webhook}
          open={isEditModalOpen}
          onOpenChange={setIsEditModalOpen}
        />
      )}
    </>
  );
};

export type WebhookRow = { metadata: { id: string } } & (
  | { type: 'incoming'; webhook: V1Webhook }
  | { type: 'outgoing'; webhook: V1OutboundWebhook }
);

export const webhookTypeLabels: Record<WebhookRow['type'], string> = {
  incoming: 'Incoming',
  outgoing: 'Outgoing',
};

export const WebhookColumn = {
  name: 'Name',
  type: 'Type',
  source: 'Source',
  workflow: 'Workflow',
  destinationUrl: 'Destination URL',
  events: 'Events',
  scope: 'Scope',
  authMethod: 'Auth Method',
  actions: 'Actions',
};

type WebhookColumnKey = keyof typeof WebhookColumn;

export const nameKey: WebhookColumnKey = 'name';
export const typeKey: WebhookColumnKey = 'type';
export const sourceKey: WebhookColumnKey = 'source';

const NotApplicable = () => (
  <span className="text-xs text-muted-foreground">—</span>
);

const TruncatedCode = ({ text }: { text: string }) => (
  <code className="rounded bg-muted px-2 py-1 text-xs" title={text}>
    {text.length > 25 ? `${text.slice(0, 25)}...` : text}
  </code>
);

const webhookColumn = (
  key: WebhookColumnKey,
  renderCell: (row: WebhookRow) => JSX.Element,
): ColumnDef<WebhookRow> => ({
  id: key,
  accessorFn: (row) => row,
  header: ({ column }) => (
    <DataTableColumnHeader column={column} title={WebhookColumn[key]} />
  ),
  cell: ({ row }) => renderCell(row.original),
  enableSorting: false,
  enableHiding: key !== 'name' && key !== 'actions',
});

export const webhookColumns: ColumnDef<WebhookRow>[] = [
  webhookColumn('name', (row) => <span>{row.webhook.name}</span>),
  webhookColumn('type', (row) => (
    <span className="flex flex-row items-center gap-x-2">
      {row.type === 'incoming' ? (
        <ArrowDownLeft className="size-4" />
      ) : (
        <ArrowUpRight className="size-4" />
      )}
      {webhookTypeLabels[row.type]}
    </span>
  )),
  webhookColumn('source', (row) =>
    row.type === 'incoming' ? (
      <SourceName sourceName={row.webhook.sourceName} />
    ) : (
      <NotApplicable />
    ),
  ),
  webhookColumn('workflow', (row) =>
    row.type === 'outgoing' ? (
      <OutboundWebhookWorkflowName workflowId={row.webhook.workflowId} />
    ) : (
      <NotApplicable />
    ),
  ),
  webhookColumn('destinationUrl', (row) =>
    row.type === 'outgoing' ? (
      <code className="break-all rounded bg-muted px-2 py-1 text-xs">
        {row.webhook.destinationUrl}
      </code>
    ) : (
      <NotApplicable />
    ),
  ),
  webhookColumn('events', (row) =>
    row.type === 'incoming' ? (
      <TruncatedCode text={row.webhook.eventKeyExpression} />
    ) : (
      <div className="flex flex-wrap gap-1">
        {row.webhook.subscriptions.map((eventType) => (
          <Badge key={eventType} variant="secondary">
            {eventTypeLabels[eventType]}
          </Badge>
        ))}
      </div>
    ),
  ),
  webhookColumn('scope', (row) =>
    row.type === 'incoming' && row.webhook.scopeExpression ? (
      <TruncatedCode text={row.webhook.scopeExpression} />
    ) : (
      <NotApplicable />
    ),
  ),
  webhookColumn('authMethod', (row) =>
    row.type === 'incoming' ? (
      <AuthMethod authMethod={row.webhook.authType} />
    ) : (
      <NotApplicable />
    ),
  ),
  webhookColumn('actions', (row) =>
    row.type === 'incoming' ? (
      <WebhookActionsCell webhook={row.webhook} />
    ) : (
      <DeleteOutboundWebhookButton webhook={row.webhook} />
    ),
  ),
];
