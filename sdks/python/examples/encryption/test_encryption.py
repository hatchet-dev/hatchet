import json
from subprocess import Popen
from typing import Any

import pytest

from examples.encryption.worker import (
    EncryptedInput,
    encrypted_workflow,
    hatchet,
    shout,
)
from hatchet_sdk import Hatchet


@pytest.mark.parametrize(
    "on_demand_worker",
    [
        ["poetry", "run", "python", "examples/encryption/worker.py"],
    ],
    indirect=True,
)
@pytest.mark.asyncio(loop_scope="session")
async def test_engine_only_stores_ciphertext(on_demand_worker: Popen[Any]) -> None:
    ref = await encrypted_workflow.aio_run(
        EncryptedInput(name="Anna Karenina", role="protagonist"),
        wait_for_result=False,
    )

    result = await ref.aio_result()

    assert result[shout.name] == {"summary": "ANNA KARENINA: PROTAGONIST"}

    details_with_key = await hatchet.runs.aio_get(ref.workflow_run_id)

    assert "anna karenina" in json.dumps(details_with_key.run.input).lower()

    ## A client without the key only omits payloads that are encrypted, so plain text
    ## in the OLAP db would show up here.
    details_without_key = await Hatchet().runs.aio_get(ref.workflow_run_id)
    readable_without_key = json.dumps(
        [details_without_key.run.input, details_without_key.run.output]
        + [[task.input, task.output] for task in details_without_key.tasks]
    ).lower()

    assert "anna karenina" not in readable_without_key
    assert "protagonist" not in readable_without_key
