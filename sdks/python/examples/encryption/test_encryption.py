import json
from subprocess import Popen
from typing import Any

import pytest

from examples.encryption.worker import PatientInput, encrypted_workflow, hatchet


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
        PatientInput(patient_name="Ada Lovelace", diagnosis="chronic curiosity"),
        wait_for_result=False,
    )

    result = await ref.aio_result()

    assert result["shout"] == {"summary": "ADA LOVELACE: CHRONIC CURIOSITY"}

    details = await hatchet.runs.aio_get(ref.workflow_run_id)
    stored = json.dumps(
        [details.run.input] + [task.output for task in details.tasks]
    ).lower()

    assert "__hatchet_encrypted_payload" in stored
    assert "lovelace" not in stored
    assert "curiosity" not in stored
