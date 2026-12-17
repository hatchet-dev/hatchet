from pydantic import BaseModel

from hatchet_sdk import Context, Hatchet

hatchet = Hatchet()


# > Define the step library
class LeadInput(BaseModel):
    email: str


class Company(BaseModel):
    employees: int


class CustomerHistory(BaseModel):
    previous_deals: int


class SentMessage(BaseModel):
    message: str


class CrmRecord(BaseModel):
    email: str


@hatchet.task(input_validator=LeadInput)
async def look_up_company(input: LeadInput, ctx: Context) -> Company:
    return Company(employees=5000 if input.email.endswith("@bigco.com") else 10)


@hatchet.task(input_validator=LeadInput)
async def check_crm(input: LeadInput, ctx: Context) -> CustomerHistory:
    return CustomerHistory(
        previous_deals=2 if input.email.endswith("@smallco.com") else 0
    )


@hatchet.task(input_validator=LeadInput)
async def notify_sales(input: LeadInput, ctx: Context) -> SentMessage:
    return SentMessage(message=f"New lead: {input.email}")


@hatchet.task(input_validator=LeadInput)
async def send_welcome_email(input: LeadInput, ctx: Context) -> SentMessage:
    return SentMessage(message=f"Welcome, {input.email}!")


@hatchet.task(input_validator=LeadInput)
async def send_follow_up_email(input: LeadInput, ctx: Context) -> SentMessage:
    return SentMessage(message=f"Any questions, {input.email}?")


@hatchet.task(input_validator=LeadInput)
async def update_crm(input: LeadInput, ctx: Context) -> CrmRecord:
    return CrmRecord(email=input.email)


# !!


def main() -> None:
    # > Register the step library
    worker = hatchet.worker(
        "dag-builder-worker",
        workflows=[
            look_up_company,
            check_crm,
            notify_sales,
            send_welcome_email,
            send_follow_up_email,
            update_crm,
        ],
    )
    worker.start()
    # !!


if __name__ == "__main__":
    main()
