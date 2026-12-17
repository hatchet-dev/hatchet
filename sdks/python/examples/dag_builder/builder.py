from datetime import timedelta
from typing import Any, Literal

from pydantic import BaseModel

from examples.dag_builder.worker import (
    LeadInput,
    check_crm,
    enrich_lead,
    hatchet,
    notify_sales,
    score_lead,
    send_follow_up,
    send_nurture_email,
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
    id: str
    steps: list[StepDefinition]


# !!

# > Write an example definition
lead_routing_definition = DagDefinition(
    id="customer-123",
    steps=[
        StepDefinition(task=enrich_lead.name),
        StepDefinition(task=check_crm.name),
        StepDefinition(task=score_lead.name, after=[enrich_lead.name, check_crm.name]),
        StepDefinition(
            task=notify_sales.name,
            after=[score_lead.name],
            skip_if=SkipIf(step=score_lead.name, field="score", operator="<", value=50),
        ),
        StepDefinition(
            task=send_follow_up.name, after=[notify_sales.name], delay_seconds=2
        ),
        StepDefinition(
            task=send_nurture_email.name,
            after=[score_lead.name],
            skip_if=SkipIf(
                step=score_lead.name, field="score", operator=">=", value=50
            ),
        ),
        StepDefinition(
            task=update_crm.name, after=[send_follow_up.name, send_nurture_email.name]
        ),
    ],
)
# !!

# > Build a DAG from a definition
STEP_LIBRARY: dict[str, Standalone[LeadInput, Any]] = {
    step.name: step
    for step in (
        enrich_lead,
        check_crm,
        score_lead,
        notify_sales,
        send_follow_up,
        send_nurture_email,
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
        name=f"lead-routing-{definition.id}",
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
