import { Button } from './button';
import { useToast } from '@/components/v1/hooks/use-toast';
import { cn } from '@/lib/utils';
import { CheckIcon } from '@heroicons/react/24/outline';
import { CopyIcon } from '@radix-ui/react-icons';
import React, { useState } from 'react';

type Props = {
  text: string;
  className?: string;
  withText?: boolean;
  onCopy?: () => void;
};

const CopyToClipboard: React.FC<Props> = ({
  text,
  className,
  withText,
  onCopy,
}) => {
  const [successCopy, setSuccessCopy] = useState(false);
  const { toast } = useToast();

  return (
    <Button
      type="button"
      aria-label={successCopy ? 'Copied' : 'Copy to clipboard'}
      className={cn(
        className,
        withText
          ? 'mt-2 flex cursor-pointer flex-row items-center gap-2'
          : 'h-6 w-6 cursor-pointer p-0',
      )}
      variant={withText ? 'default' : 'ghost'}
      onClick={async (event) => {
        try {
          if (navigator.clipboard) {
            await navigator.clipboard.writeText(text);
          } else {
            const textarea = document.createElement('textarea');
            const focused = document.activeElement;
            textarea.value = text;
            textarea.readOnly = true;
            textarea.style.cssText =
              'position: fixed; opacity: 0; pointer-events: none';
            event.currentTarget.parentElement!.appendChild(textarea);
            try {
              textarea.select();
              if (!document.execCommand('copy')) {
                throw new Error('Copy failed');
              }
            } finally {
              textarea.remove();
              if (focused instanceof HTMLElement) {
                focused.focus({ preventScroll: true });
              }
            }
          }
        } catch {
          toast({
            title: 'Unable to copy to clipboard',
            description: 'Select the text and copy it manually.',
            variant: 'destructive',
          });
          return;
        }
        setSuccessCopy(true);
        // eslint-disable-next-line @typescript-eslint/no-unused-expressions
        onCopy && onCopy();
        setTimeout(() => {
          setSuccessCopy(false);
        }, 2000);
      }}
    >
      {successCopy ? (
        <CheckIcon className="h-4 w-4" />
      ) : (
        <CopyIcon className="h-4 w-4" />
      )}
      {withText && (successCopy ? 'Copied' : 'Copy to clipboard')}
    </Button>
  );
};

export default CopyToClipboard;
