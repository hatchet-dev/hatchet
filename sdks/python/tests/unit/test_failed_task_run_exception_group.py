import pickle

import pytest
from pydantic import BaseModel, TypeAdapter, field_validator

from hatchet_sdk.encryption import validate_payload
from hatchet_sdk.exceptions import FailedTaskRunExceptionGroup, TaskRunError


def test_empty_exception_list_falls_back_to_an_error_carrying_the_message() -> None:
    group = FailedTaskRunExceptionGroup("run failed", [])

    assert len(group.exceptions) == 1
    assert group.exceptions[0].exc == "run failed"


def test_exception_group_is_caught_by_except_star_and_not_by_value_error() -> None:
    error = TaskRunError(
        exc="boom", exc_type="RuntimeError", trace="", task_run_external_id="task-1"
    )

    assert not isinstance(
        FailedTaskRunExceptionGroup("run failed", [error]), ValueError
    )

    caught: list[TaskRunError | ExceptionGroup[TaskRunError]] = []
    try:
        raise FailedTaskRunExceptionGroup("run failed", [error])
    except* TaskRunError as matched:
        caught.extend(matched.exceptions)

    assert caught == [error]


def test_task_errors_are_matchable_and_survive_pickling_and_splitting() -> None:
    first = TaskRunError(
        exc="step1 failed", exc_type="ValueError", trace="", task_run_external_id="1"
    )
    second = TaskRunError(
        exc="step2 failed", exc_type="ValueError", trace="", task_run_external_id="2"
    )
    group = FailedTaskRunExceptionGroup("run failed", [first, second])

    with pytest.raises(FailedTaskRunExceptionGroup, match="step2 failed"):
        raise group

    assert str(pickle.loads(pickle.dumps(group))) == str(group)

    only_first = group.subgroup(
        lambda e: isinstance(e, TaskRunError) and e.exc == "step1 failed"
    )
    assert only_first is not None
    assert str(only_first) == str(FailedTaskRunExceptionGroup("run failed", [first]))


def test_validation_error_of_encrypted_payload_reports_no_payload_data() -> None:
    class Summary(BaseModel):
        summary: str
        count: int
        counts_by_name: dict[str, int]

        @field_validator("summary")
        @classmethod
        def reject_every_summary(cls, summary: str) -> str:
            raise ValueError(f"rejected {summary}")

    ## Built at runtime, because the traceback quotes the source lines of this test.
    plaintext = "anna karenina".upper()

    def fail_validation() -> None:
        try:
            validate_payload(
                TypeAdapter(Summary),
                {"summary": plaintext, "counts_by_name": {plaintext: "many"}},
                hide_input_values_in_errors=True,
            )
        except ValueError as e:
            raise RuntimeError(f"wrapped by the task: {e}") from e

    with pytest.raises(RuntimeError) as exc_info:
        fail_validation()

    serialized = TaskRunError._from_exception(exc_info.value, None)._serialize(
        include_metadata=True
    )

    assert (
        "3 validation error(s) for Summary: value_error, missing, int_parsing"
        in serialized
    )
    assert plaintext not in serialized
