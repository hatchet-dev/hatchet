from abc import ABC, abstractmethod
from datetime import datetime, timedelta
from enum import Enum
from typing import TYPE_CHECKING
from uuid import uuid4

from pydantic import BaseModel, Field
from typing_extensions import override

from hatchet_sdk.config import ClientConfig
from hatchet_sdk.contracts.v1.shared.condition_pb2 import Action as ProtoAction
from hatchet_sdk.contracts.v1.shared.condition_pb2 import (
    BaseMatchCondition,
    DurableEventListenerConditions,
    ParentOverrideMatchCondition,
    SleepMatchCondition,
    TaskConditions,
    UserEventMatchCondition,
)
from hatchet_sdk.utils.proto_enums import convert_python_enum_to_proto
from hatchet_sdk.utils.timedelta_to_expression import (
    timedelta_to_expr,
)

if TYPE_CHECKING:
    from hatchet_sdk.runnables.task import Task
    from hatchet_sdk.runnables.types import R, TWorkflowInput
    from hatchet_sdk.runnables.workflow import Standalone


def generate_or_group_id() -> str:
    return str(uuid4())


def task_of_task_or_standalone(
    task: "Task[TWorkflowInput, R] | Standalone[TWorkflowInput, R]",
) -> "Task[TWorkflowInput, R]":
    from hatchet_sdk.runnables.workflow import Standalone

    return task._task if isinstance(task, Standalone) else task


class _Action(Enum):
    CREATE = 0
    QUEUE = 1
    CANCEL = 2
    SKIP = 3


class BaseCondition(BaseModel):
    readable_data_key: str
    action: _Action | None = None
    or_group_id: str = Field(default_factory=generate_or_group_id)
    expression: str | None = None

    def _to_proto(self) -> BaseMatchCondition:
        return BaseMatchCondition(
            readable_data_key=self.readable_data_key,
            action=convert_python_enum_to_proto(self.action, ProtoAction),
            or_group_id=self.or_group_id,
            expression=self.expression,
        )


class Condition(ABC):
    def __init__(self, base: BaseCondition) -> None:
        self._base = base

    @abstractmethod
    def _to_proto(
        self, config: ClientConfig
    ) -> UserEventMatchCondition | ParentOverrideMatchCondition | SleepMatchCondition:
        pass


class SleepCondition(Condition):
    def __init__(
        self, duration: timedelta, *, readable_data_key: str | None = None
    ) -> None:
        super().__init__(
            BaseCondition(
                readable_data_key=readable_data_key
                or f"sleep:{timedelta_to_expr(duration)}",
            )
        )

        self.duration = duration

    @override
    def _to_proto(self, config: ClientConfig) -> SleepMatchCondition:
        return SleepMatchCondition(
            base=self._base._to_proto(),
            sleep_for=timedelta_to_expr(self.duration),
        )


class UserEventCondition(Condition):
    def __init__(
        self,
        event_key: str,
        *,
        expression: str | None = None,
        readable_data_key: str | None = None,
        scope: str | None = None,
        consider_events_since: datetime | None = None,
    ) -> None:
        super().__init__(
            BaseCondition(
                readable_data_key=readable_data_key or event_key,
                expression=expression,
            )
        )

        self.event_key = event_key
        self.expression = expression
        self.scope = scope
        self.consider_events_since = consider_events_since

    @override
    def _to_proto(self, config: ClientConfig) -> UserEventMatchCondition:
        return UserEventMatchCondition(
            base=self._base._to_proto(),
            user_event_key=config.apply_namespace(self.event_key),
            event_scope=self.scope,
            consider_events_since=self.consider_events_since,
        )


class ParentCondition(Condition):
    def __init__(
        self,
        parent: "Task[TWorkflowInput, R] | Standalone[TWorkflowInput, R]",
        *,
        expression: str | None = None,
        readable_data_key: str | None = None,
    ) -> None:
        parent = task_of_task_or_standalone(parent)

        super().__init__(
            BaseCondition(
                readable_data_key=readable_data_key
                or parent.name + (f":{expression}" if expression else ""),
                expression=expression,
            )
        )

        self.parent = parent

    @override
    def _to_proto(self, config: ClientConfig) -> ParentOverrideMatchCondition:
        return ParentOverrideMatchCondition(
            base=self._base._to_proto(),
            parent_readable_id=self.parent.name,
        )


class OrGroup:
    def __init__(self, conditions: list[Condition]) -> None:
        self.or_group_id = generate_or_group_id()
        self.conditions = conditions


def or_(*conditions: Condition) -> OrGroup:
    return OrGroup(conditions=list(conditions))


def flatten_conditions(conditions: list[Condition | OrGroup]) -> list[Condition]:
    flattened: list[Condition] = []

    for condition in conditions:
        if isinstance(condition, OrGroup):
            for or_condition in condition.conditions:
                or_condition._base.or_group_id = condition.or_group_id

            flattened.extend(condition.conditions)
        else:
            flattened.append(condition)

    return flattened


def raise_for_duplicate_readable_data_keys(conditions: list[Condition]) -> None:
    readable_data_keys = [c._base.readable_data_key for c in conditions]

    if len(set(readable_data_keys)) != len(readable_data_keys):
        raise ValueError("Conditions must have unique readable data keys.")


def build_conditions_proto(
    conditions: list[Condition], config: ClientConfig
) -> DurableEventListenerConditions:
    return DurableEventListenerConditions(
        sleep_conditions=[
            c._to_proto(config) for c in conditions if isinstance(c, SleepCondition)
        ],
        user_event_conditions=[
            c._to_proto(config) for c in conditions if isinstance(c, UserEventCondition)
        ],
    )


def build_task_conditions_proto(
    wait_for: list[Condition],
    skip_if: list[Condition],
    cancel_if: list[Condition],
    config: ClientConfig,
) -> TaskConditions:
    for condition in wait_for:
        condition._base.action = _Action.QUEUE

    for condition in cancel_if:
        condition._base.action = _Action.CANCEL

    for condition in skip_if:
        condition._base.action = _Action.SKIP

    conditions = wait_for + cancel_if + skip_if

    raise_for_duplicate_readable_data_keys(conditions)

    return TaskConditions(
        parent_override_conditions=[
            c._to_proto(config) for c in conditions if isinstance(c, ParentCondition)
        ],
        sleep_conditions=[
            c._to_proto(config) for c in conditions if isinstance(c, SleepCondition)
        ],
        user_event_conditions=[
            c._to_proto(config) for c in conditions if isinstance(c, UserEventCondition)
        ],
    )
