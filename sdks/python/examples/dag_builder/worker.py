from pydantic import BaseModel

from hatchet_sdk import Context, Hatchet

hatchet = Hatchet()


# > Define the step library
class LeadInput(BaseModel):
    email: str


class EnrichedLead(BaseModel):
    employees: int


class CustomerHistory(BaseModel):
    previous_deals: int


class LeadScore(BaseModel):
    score: int


class SentMessage(BaseModel):
    message: str


class CrmRecord(BaseModel):
    last_message: str


@hatchet.task(input_validator=LeadInput)
def enrich_lead(input: LeadInput, ctx: Context) -> EnrichedLead:
    return EnrichedLead(employees=5000 if input.email.endswith("@bigco.com") else 10)


@hatchet.task(input_validator=LeadInput)
def check_crm(input: LeadInput, ctx: Context) -> CustomerHistory:
    return CustomerHistory(
        previous_deals=1 if input.email.endswith("@bigco.com") else 0
    )


@hatchet.task(input_validator=LeadInput)
def score_lead(input: LeadInput, ctx: Context) -> LeadScore:
    employees = ctx.task_output(enrich_lead).employees
    previous_deals = ctx.task_output(check_crm).previous_deals

    return LeadScore(score=min(employees // 100 + previous_deals * 25, 100))


@hatchet.task(input_validator=LeadInput)
def notify_sales(input: LeadInput, ctx: Context) -> SentMessage:
    return SentMessage(message=f"New lead: {input.email}")


@hatchet.task(input_validator=LeadInput)
def send_follow_up(input: LeadInput, ctx: Context) -> SentMessage:
    return SentMessage(message=f"Do you have time for a call, {input.email}?")


@hatchet.task(input_validator=LeadInput)
def send_nurture_email(input: LeadInput, ctx: Context) -> SentMessage:
    return SentMessage(message=f"Welcome, {input.email}!")


@hatchet.task(input_validator=LeadInput)
def update_crm(input: LeadInput, ctx: Context) -> CrmRecord:
    if ctx.was_skipped(send_follow_up):
        return CrmRecord(last_message=ctx.task_output(send_nurture_email).message)

    return CrmRecord(last_message=ctx.task_output(send_follow_up).message)


# !!


def main() -> None:
    # > Register the step library
    worker = hatchet.worker(
        "dag-builder-worker",
        workflows=[
            enrich_lead,
            check_crm,
            score_lead,
            notify_sales,
            send_follow_up,
            send_nurture_email,
            update_crm,
        ],
    )
    worker.start()
    # !!


if __name__ == "__main__":
    main()
