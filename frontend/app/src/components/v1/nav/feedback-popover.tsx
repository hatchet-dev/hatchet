import { useToast } from '@/components/v1/hooks/use-toast';
import { SidebarButtonPrimaryAction } from '@/components/v1/nav/sidebar-buttons';
import { Button } from '@/components/v1/ui/button';
import { Checkbox } from '@/components/v1/ui/checkbox';
import { Label } from '@/components/v1/ui/label';
import {
  Popover,
  PopoverContent,
  PopoverTrigger,
} from '@/components/v1/ui/popover';
import { Textarea } from '@/components/v1/ui/textarea';
import { useAnalytics } from '@/hooks/use-analytics';
import { cn } from '@/lib/utils';
import { usePostHogStatus } from '@/providers/posthog';
import { SurveyEventName, SurveyEventProperties } from 'posthog-js';
import { usePostHog } from 'posthog-js/react';
import { useId, useState } from 'react';
import { RiFeedbackLine } from 'react-icons/ri';

// IDs of the "Dashboard feedback" API survey in PostHog. Responses are keyed by
// question ID, so these must match the survey definition there.
const SURVEY = {
  id: '01a27a30-96f7-0000-9ac3-e6434a019b5a',
  name: 'Dashboard feedback',
  questions: {
    kind: {
      id: '1be5231d-eadd-431a-8c90-38ab9567cf05',
      question: 'What kind of feedback is this?',
    },
    details: {
      id: 'cfa37fda-2e0c-4381-ae26-3ef155655b91',
      question: 'Tell us more',
    },
    contact: {
      id: '03cdd85b-8f9d-47c9-94ee-482c5bd1e5b5',
      question: 'Can we contact you about this?',
    },
  },
} as const;

const KINDS = [
  "Something's broken",
  "Something's confusing",
  'Feature request',
  'Other',
] as const;

type Kind = (typeof KINDS)[number];

export function FeedbackPopover({ collapsed }: { collapsed: boolean }) {
  const posthog = usePostHog();
  const { isReady, isCapturePaused } = usePostHogStatus();
  const { capture, isAvailable } = useAnalytics();
  const { toast } = useToast();
  const detailsId = useId();
  const contactId = useId();

  const [open, setOpen] = useState(false);
  const [kind, setKind] = useState<Kind>();
  const [details, setDetails] = useState('');
  const [canContact, setCanContact] = useState(true);

  if (!isReady || isCapturePaused || !isAvailable || !posthog.is_capturing()) {
    return null;
  }

  // Without analytics consent, events are sent cookieless and never tied to
  // the user, so there is no one to contact.
  const isAnonymous = posthog.has_opted_out_capturing();

  const reset = () => {
    setKind(undefined);
    setDetails('');
    setCanContact(true);
  };

  const onOpenChange = (next: boolean) => {
    capture(next ? SurveyEventName.SHOWN : SurveyEventName.DISMISSED, {
      [SurveyEventProperties.SURVEY_ID]: SURVEY.id,
      [SurveyEventProperties.SURVEY_NAME]: SURVEY.name,
    });
    setOpen(next);
  };

  const trimmed = details.trim();
  const canSubmit = !!kind && trimmed.length > 0;

  const submit = (e: React.FormEvent) => {
    e.preventDefault();
    if (!canSubmit) {
      return;
    }

    const { questions } = SURVEY;
    const answers = [
      { ...questions.kind, response: kind },
      { ...questions.details, response: trimmed },
      ...(isAnonymous
        ? []
        : [{ ...questions.contact, response: canContact ? 'Yes' : 'No' }]),
    ];

    capture(SurveyEventName.SENT, {
      [SurveyEventProperties.SURVEY_ID]: SURVEY.id,
      [SurveyEventProperties.SURVEY_NAME]: SURVEY.name,
      [SurveyEventProperties.SURVEY_COMPLETED]: true,
      [SurveyEventProperties.SURVEY_QUESTIONS]: answers,
      ...Object.fromEntries(
        answers.map((a) => [`$survey_response_${a.id}`, a.response]),
      ),
    });

    setOpen(false);
    reset();
    toast({ title: 'Thanks for your feedback', duration: 4000 });
  };

  return (
    <Popover open={open} onOpenChange={onOpenChange}>
      <PopoverTrigger asChild>
        {collapsed ? (
          <Button
            variant="icon"
            size="icon"
            aria-label="Send feedback"
            hoverText="Send feedback"
            hoverTextSide="right"
            className="w-10"
          >
            <RiFeedbackLine className="size-5" />
          </Button>
        ) : (
          <SidebarButtonPrimaryAction
            name="Send feedback"
            icon={<RiFeedbackLine className="mr-2 size-4" />}
          />
        )}
      </PopoverTrigger>
      <PopoverContent side="right" align="end" className="w-80">
        <form onSubmit={submit} className="flex flex-col gap-4">
          <fieldset className="flex flex-col gap-2">
            <legend className="mb-2 text-sm font-medium">
              {SURVEY.questions.kind.question}
            </legend>
            <div className="flex flex-wrap gap-1.5">
              {KINDS.map((k) => (
                <Button
                  key={k}
                  type="button"
                  size="sm"
                  variant="outline"
                  aria-pressed={kind === k}
                  onClick={() => setKind(k)}
                  className={cn(
                    'h-7 font-normal',
                    kind === k &&
                      'border-primary bg-accent text-accent-foreground',
                  )}
                >
                  {k}
                </Button>
              ))}
            </div>
          </fieldset>

          <div className="flex flex-col gap-2">
            <Label htmlFor={detailsId}>
              {SURVEY.questions.details.question}
            </Label>
            <Textarea
              id={detailsId}
              rows={4}
              value={details}
              onChange={(e) => setDetails(e.target.value)}
              placeholder="What were you trying to do, and what happened?"
            />
            <p className="text-xs text-muted-foreground">
              Please don&apos;t paste secrets or payload data.
            </p>
          </div>

          {!isAnonymous && (
            <div className="flex items-center gap-2">
              <Checkbox
                id={contactId}
                checked={canContact}
                onCheckedChange={(v) => setCanContact(v === true)}
              />
              <Label htmlFor={contactId} className="font-normal">
                You can contact me about this
              </Label>
            </div>
          )}

          <Button type="submit" size="sm" disabled={!canSubmit}>
            Send feedback
          </Button>
        </form>
      </PopoverContent>
    </Popover>
  );
}
