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

    ## checking that the OLAP db also doesn't persist the payload in plain text (REST API returns encrypted envelope too)
    details = await hatchet.runs.aio_get(ref.workflow_run_id)
    stored = json.dumps(
        [details.run.input] + [task.output for task in details.tasks]
    ).lower()

    assert "__hatchet_encrypted_payload" in stored
    assert "anna karenina" not in stored
    assert "protagonist" not in stored
