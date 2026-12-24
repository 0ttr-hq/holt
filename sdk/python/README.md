# Holt Python SDK

Zero-dependency Python 3.10+ client for the Holt HTTP API (single-tenant and multi-tenant).

## Install

```bash
pip install ./sdk/python
```

## Usage

```python
from holt_client import HoltClient

client = HoltClient("http://127.0.0.1:8790", token="holt_sk_...")
print(client.healthz())

created = client.add(
    title="Deployment runbook",
    content="Run go test ./... before building the release binary.",
    bucket="team",
    scope="engineering",
    tags=["deploy", "go"],
)

results = client.search("deployment runbook", bucket="team", limit=5)
```
