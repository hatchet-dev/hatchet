import { EnvironmentBadge } from './environment-badge';
import { EnvironmentForm, isEnvironmentDraftValid } from './environment-form';
import { ConfirmDialog } from '@/components/v1/molecules/confirm-dialog';
import { EmptyState } from '@/components/v1/molecules/empty-state/empty-state';
import { Button } from '@/components/v1/ui/button';
import {
  Dialog,
  DialogContent,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from '@/components/v1/ui/dialog';
import { InlineError } from '@/components/v1/ui/inline-error';
import { Spinner } from '@/components/v1/ui/loading';
import type { OrganizationEnvironment } from '@/lib/api/generated/control-plane/data-contracts';
import type { EnvironmentDraft } from '@/lib/environments';
import { ENVIRONMENT_COLORS } from '@/lib/environments';
import { cn } from '@/lib/utils';
import {
  ArrowDownIcon,
  ArrowUpIcon,
  Bars3Icon,
  PencilSquareIcon,
  PlusIcon,
  TrashIcon,
} from '@heroicons/react/24/outline';
import { useState } from 'react';

export interface EnvironmentsListProps {
  environments: OrganizationEnvironment[];
  canManage: boolean;
  isPending?: boolean;
  errors?: string[];
  onClearErrors?: () => void;
  onCreate: (draft: EnvironmentDraft) => Promise<void>;
  onUpdate: (id: string, draft: EnvironmentDraft) => Promise<void>;
  onDelete: (id: string) => Promise<void>;
  onReorder: (environmentIds: string[]) => void;
}

type Editing = { id?: string; draft: EnvironmentDraft };

const NEW_DRAFT: EnvironmentDraft = {
  name: '',
  shortName: '',
  color: ENVIRONMENT_COLORS[4].value,
};

function move<T>(items: T[], from: number, to: number): T[] {
  const next = [...items];
  const [item] = next.splice(from, 1);
  next.splice(to, 0, item);
  return next;
}

export function EnvironmentsList({
  environments,
  canManage,
  isPending,
  errors = [],
  onClearErrors,
  onCreate,
  onUpdate,
  onDelete,
  onReorder,
}: EnvironmentsListProps) {
  const [editing, setEditing] = useState<Editing>();
  const [deleting, setDeleting] = useState<OrganizationEnvironment>();
  const [dragIndex, setDragIndex] = useState<number>();
  const [dropIndex, setDropIndex] = useState<number>();

  const openEditing = (next: Editing) => {
    onClearErrors?.();
    setEditing(next);
  };
  const closeEditing = () => {
    onClearErrors?.();
    setEditing(undefined);
  };
  const openDeleting = (env: OrganizationEnvironment) => {
    onClearErrors?.();
    setDeleting(env);
  };
  const closeDeleting = () => {
    onClearErrors?.();
    setDeleting(undefined);
  };

  const reorder = (from: number, to: number) => {
    if (from === to || to < 0 || to >= environments.length) {
      return;
    }
    onReorder(move(environments, from, to).map((env) => env.metadata.id));
  };

  const save = async () => {
    if (!editing) {
      return;
    }
    const draft = { ...editing.draft, name: editing.draft.name.trim() };
    await (editing.id ? onUpdate(editing.id, draft) : onCreate(draft));
    closeEditing();
  };

  const newButton = canManage && (
    <Button
      size="sm"
      onClick={() => openEditing({ draft: NEW_DRAFT })}
      disabled={isPending}
    >
      <PlusIcon className="mr-1 size-4" />
      New environment
    </Button>
  );

  return (
    <div className="flex flex-col gap-4">
      {environments.length === 0 ? (
        <EmptyState
          title="No environments yet"
          description={
            canManage
              ? 'Create environments like Development or Production to label tenants in the tenant switcher.'
              : 'An organization owner can create environments to label tenants in the tenant switcher.'
          }
          buttons={
            canManage
              ? [
                  {
                    label: 'New environment',
                    onClick: () => openEditing({ draft: NEW_DRAFT }),
                  },
                ]
              : undefined
          }
        />
      ) : (
        <>
          {canManage && <div className="flex justify-end">{newButton}</div>}
          <ul
            aria-label="Environments"
            className="divide-y overflow-hidden rounded-md border"
          >
            {environments.map((env, index) => (
              <li
                key={env.metadata.id}
                draggable={canManage && !isPending}
                onDragStart={(e) => {
                  e.dataTransfer.effectAllowed = 'move';
                  setDragIndex(index);
                }}
                onDragOver={(e) => {
                  if (dragIndex === undefined) {
                    return;
                  }
                  e.preventDefault();
                  setDropIndex(index);
                }}
                onDrop={(e) => {
                  e.preventDefault();
                  if (dragIndex !== undefined) {
                    reorder(dragIndex, index);
                  }
                  setDragIndex(undefined);
                  setDropIndex(undefined);
                }}
                onDragEnd={() => {
                  setDragIndex(undefined);
                  setDropIndex(undefined);
                }}
                className={cn(
                  'group flex items-center gap-3 bg-background px-3 py-2.5 text-sm',
                  dragIndex === index && 'opacity-50',
                  dropIndex === index &&
                    dragIndex !== index &&
                    'bg-accent ring-1 ring-inset ring-ring',
                )}
              >
                {canManage && (
                  <Bars3Icon
                    aria-hidden
                    className="size-4 shrink-0 cursor-grab text-muted-foreground"
                  />
                )}
                <EnvironmentBadge environment={env} />
                <span className="min-w-0 flex-1 truncate font-medium">
                  {env.name}
                </span>
                {canManage && (
                  <span className="flex shrink-0 items-center gap-0.5">
                    <Button
                      variant="ghost"
                      size="icon"
                      className="size-7"
                      aria-label={`Move ${env.name} up`}
                      disabled={isPending || index === 0}
                      onClick={() => reorder(index, index - 1)}
                    >
                      <ArrowUpIcon className="size-3.5" />
                    </Button>
                    <Button
                      variant="ghost"
                      size="icon"
                      className="size-7"
                      aria-label={`Move ${env.name} down`}
                      disabled={isPending || index === environments.length - 1}
                      onClick={() => reorder(index, index + 1)}
                    >
                      <ArrowDownIcon className="size-3.5" />
                    </Button>
                    <Button
                      variant="ghost"
                      size="icon"
                      className="size-7"
                      aria-label={`Edit ${env.name}`}
                      disabled={isPending}
                      onClick={() =>
                        openEditing({
                          id: env.metadata.id,
                          draft: {
                            name: env.name,
                            shortName: env.shortName,
                            color: env.color,
                          },
                        })
                      }
                    >
                      <PencilSquareIcon className="size-3.5" />
                    </Button>
                    <Button
                      variant="ghost"
                      size="icon"
                      className="size-7 hover:text-destructive"
                      aria-label={`Delete ${env.name}`}
                      disabled={isPending}
                      onClick={() => openDeleting(env)}
                    >
                      <TrashIcon className="size-3.5" />
                    </Button>
                  </span>
                )}
              </li>
            ))}
          </ul>
        </>
      )}

      {!editing && !deleting && <InlineError errors={errors} />}

      <Dialog open={!!editing} onOpenChange={(open) => !open && closeEditing()}>
        <DialogContent className="max-w-[420px]">
          <DialogHeader>
            <DialogTitle>
              {editing?.id ? 'Edit environment' : 'New environment'}
            </DialogTitle>
          </DialogHeader>
          {editing && (
            <EnvironmentForm
              key={editing.id ?? 'new'}
              value={editing.draft}
              onChange={(draft) => setEditing({ ...editing, draft })}
            />
          )}
          <InlineError errors={errors} />
          <DialogFooter>
            <Button
              variant="outline"
              size="sm"
              onClick={() => closeEditing()}
              disabled={isPending}
            >
              Cancel
            </Button>
            <Button
              size="sm"
              onClick={() => save().catch(() => undefined)}
              disabled={
                isPending || !editing || !isEnvironmentDraftValid(editing.draft)
              }
            >
              {isPending && <Spinner className="mr-1" />}
              {editing?.id ? 'Save' : 'Create'}
            </Button>
          </DialogFooter>
        </DialogContent>
      </Dialog>

      <ConfirmDialog
        isOpen={!!deleting}
        title="Delete environment"
        description={
          <div className="space-y-3">
            <p>
              Delete <strong>{deleting?.name}</strong>? Tenants using it lose
              their label. The tenants themselves are not affected.
            </p>
            <InlineError errors={errors} />
          </div>
        }
        submitLabel="Delete"
        submitVariant="destructive"
        cancelLabel="Cancel"
        isLoading={!!isPending}
        onSubmit={() => {
          if (deleting) {
            onDelete(deleting.metadata.id)
              .then(() => closeDeleting())
              .catch(() => undefined);
          }
        }}
        onCancel={() => closeDeleting()}
      />
    </div>
  );
}
