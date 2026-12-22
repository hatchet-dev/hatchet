from typing import TYPE_CHECKING, Any, overload

from hatchet_sdk.context.context import Context
from hatchet_sdk.runnables.types import R, TWorkflowInput
from hatchet_sdk.runnables.workflow import Standalone, Workflow
from hatchet_sdk.utils.typing import JSONSerializableMapping

if TYPE_CHECKING:
    from hatchet_sdk import Hatchet


class StubsClient:
    def __init__(self, client: "Hatchet") -> None:
        self.client = client

    @overload
    def workflow(
        self,
        *,
        name: str,
        input_validator: None = None,
        default_additional_metadata: JSONSerializableMapping | None = None,
        encrypt_payloads: bool = False,
    ) -> Workflow[None]: ...

    @overload
    def workflow(
        self,
        *,
        name: str,
        input_validator: type[TWorkflowInput],
        default_additional_metadata: JSONSerializableMapping | None = None,
        encrypt_payloads: bool = False,
    ) -> Workflow[TWorkflowInput]: ...

    def workflow(
        self,
        *,
        name: str,
        input_validator: type[TWorkflowInput] | None = None,
        default_additional_metadata: JSONSerializableMapping | None = None,
        encrypt_payloads: bool = False,
    ) -> Workflow[None] | Workflow[TWorkflowInput]:
        return self.client.workflow(
            name=name,
            input_validator=input_validator,
            default_additional_metadata=default_additional_metadata,
            encrypt_payloads=encrypt_payloads,
        )

    @overload
    def task(
        self,
        *,
        name: str,
        input_validator: None = None,
        output_validator: None = None,
        default_additional_metadata: JSONSerializableMapping | None = None,
        encrypt_payloads: bool = False,
    ) -> Standalone[None, dict[str, Any]]: ...

    @overload
    def task(
        self,
        *,
        name: str,
        input_validator: None = None,
        output_validator: type[R],
        default_additional_metadata: JSONSerializableMapping | None = None,
        encrypt_payloads: bool = False,
    ) -> Standalone[None, R]: ...

    @overload
    def task(
        self,
        *,
        name: str,
        input_validator: type[TWorkflowInput],
        output_validator: None = None,
        default_additional_metadata: JSONSerializableMapping | None = None,
        encrypt_payloads: bool = False,
    ) -> Standalone[TWorkflowInput, dict[str, Any]]: ...

    @overload
    def task(
        self,
        *,
        name: str,
        input_validator: type[TWorkflowInput],
        output_validator: type[R],
        default_additional_metadata: JSONSerializableMapping | None = None,
        encrypt_payloads: bool = False,
    ) -> Standalone[TWorkflowInput, R]: ...

    def task(
        self,
        *,
        name: str,
        input_validator: type[TWorkflowInput] | None = None,
        output_validator: type[R] | None = None,
        default_additional_metadata: JSONSerializableMapping | None = None,
        encrypt_payloads: bool = False,
    ) -> (
        Standalone[None, R]
        | Standalone[TWorkflowInput, R]
        | Standalone[None, dict[str, Any]]
        | Standalone[TWorkflowInput, dict[str, Any]]
    ):
        def mock_func(input: Any, ctx: Context) -> Any:  # noqa: ANN401
            raise NotImplementedError(
                "This is a stub function and should not be called directly."
            )

        mock_func.__annotations__ = {
            "input": Any,
            "ctx": Context,
            "return": output_validator or dict[str, Any],
        }

        return self.client.task(
            name=name,
            input_validator=input_validator,
            default_additional_metadata=default_additional_metadata,
            encrypt_payloads=encrypt_payloads,
        )(mock_func)
