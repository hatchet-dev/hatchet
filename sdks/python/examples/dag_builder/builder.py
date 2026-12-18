from datetime import timedelta
from typing import Any, Literal

from pydantic import BaseModel

from examples.dag_builder.worker import (
    LeadInput,
    check_crm,
    hatchet,
    look_up_company,
    notify_sales,
    send_follow_up_email,
    send_welcome_email,
    update_crm,
)
from hatchet_sdk import (
    DynamicDag,
    DynamicDagTask,
    ParentCondition,
    SleepCondition,
    Standalone,
)


# > Define the definition format
class SkipIf(BaseModel):
    step: str
    field: str
    operator: Literal["<", ">="]
    value: int


class StepDefinition(BaseModel):
    task: str
    after: list[str] = []
    delay_seconds: int | None = None
    skip_if: SkipIf | None = None


class DagDefinition(BaseModel):
    customer_id: str
    steps: list[StepDefinition]


# !!

# > Define the first customer's workflow
acme_definition = DagDefinition(
    customer_id="acme",
    steps=[
        StepDefinition(task=look_up_company.name),
        StepDefinition(
            task=notify_sales.name,
            after=[look_up_company.name],
            skip_if=SkipIf(
                step=look_up_company.name, field="employees", operator="<", value=1000
            ),
        ),
        StepDefinition(
            task=send_welcome_email.name,
            after=[look_up_company.name],
            skip_if=SkipIf(
                step=look_up_company.name, field="employees", operator=">=", value=1000
            ),
        ),
        StepDefinition(
            task=update_crm.name, after=[notify_sales.name, send_welcome_email.name]
        ),
    ],
)
# !!

# > Define the second customer's workflow
globex_definition = DagDefinition(
    customer_id="globex",
    steps=[
        StepDefinition(task=send_welcome_email.name),
        StepDefinition(
            task=send_follow_up_email.name,
            after=[send_welcome_email.name],
            delay_seconds=2,
        ),
        StepDefinition(task=check_crm.name),
        StepDefinition(
            task=notify_sales.name,
            after=[check_crm.name],
            skip_if=SkipIf(
                step=check_crm.name, field="previous_deals", operator="<", value=1
            ),
        ),
    ],
)
# !!

# > Build a DAG from a definition
STEP_LIBRARY: dict[str, Standalone[LeadInput, Any]] = {
    step.name: step
    for step in (
        look_up_company,
        check_crm,
        notify_sales,
        send_welcome_email,
        send_follow_up_email,
        update_crm,
    )
}


def to_parent_condition(skip_if: SkipIf) -> ParentCondition:
    return ParentCondition(
        parent=STEP_LIBRARY[skip_if.step],
        expression=f"output.{skip_if.field} {skip_if.operator} {skip_if.value}",
    )


def build_dag(definition: DagDefinition) -> DynamicDag[LeadInput]:
    return hatchet.dynamic_dag(
        name=f"lead-routing-{definition.customer_id}",
        tasks=[
            DynamicDagTask(
                STEP_LIBRARY[step.task],
                parents=[STEP_LIBRARY[parent] for parent in step.after],
                wait_for=(
                    [SleepCondition(timedelta(seconds=step.delay_seconds))]
                    if step.delay_seconds
                    else []
                ),
                skip_if=[to_parent_condition(step.skip_if)] if step.skip_if else [],
            )
            for step in definition.steps
        ],
    )


# !!
