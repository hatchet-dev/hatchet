import { TableRowActions } from '@/components/v1/molecules/data-table/data-table-row-actions';
import { Button } from '@/components/v1/ui/button';
import useCanWrite from '@/hooks/use-can-write';
import type { SNSIntegration } from '@/lib/api';
import { copyTextToClipboard } from '@/lib/clipboard';
import { CheckIcon } from '@heroicons/react/24/outline';
import { CopyIcon } from '@radix-ui/react-icons';
import { useState } from 'react';

export function CopyIngestURL({ ingestUrl }: { ingestUrl: string }) {
  const [successCopy, setSuccessCopy] = useState(false);

  return (
    <Button
      variant="icon"
      onClick={() => {
        void copyTextToClipboard(ingestUrl);
        setSuccessCopy(true);

        setTimeout(() => {
          setSuccessCopy(false);
        }, 2000);
      }}
    >
      {successCopy ? (
        <CheckIcon className="size-4" />
      ) : (
        <CopyIcon className="size-4" />
      )}
      {successCopy ? 'Copied' : 'Copy ingest URL'}
    </Button>
  );
}

export function SNSActions({
  integration,
  onDeleteClick,
}: {
  integration: SNSIntegration;
  onDeleteClick: (integration: SNSIntegration) => void;
}) {
  const canWrite = useCanWrite();

  return (
    <TableRowActions
      row={integration}
      actions={
        canWrite
          ? [
              {
                label: 'Delete',
                onClick: () => onDeleteClick(integration),
              },
            ]
          : []
      }
    />
  );
}
