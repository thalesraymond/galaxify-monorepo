# Azure Container Apps Scheduled Outbox Relay Jobs

Per [ADR-0016](../../docs/adr/0016-scheduled-outbox-relay.md), each publishing service database (`user`, `daily`, `ship`, `expedition`) has its own independently configured Azure Container Apps scheduled Job running on `* * * * *` UTC with `parallelism: 1`, `replicaCompletionCount: 1`, `replicaTimeout: 60`, and `replicaRetryLimit: 1`.

All four jobs run the same container image built from [`workers/outbox-relay/Dockerfile`](../../workers/outbox-relay/Dockerfile) and hold credentials only for their own service database plus `RABBITMQ_URL`.

## Manifests

- [`jobs/outbox-relay-user.yaml`](jobs/outbox-relay-user.yaml)
- [`jobs/outbox-relay-daily.yaml`](jobs/outbox-relay-daily.yaml)
- [`jobs/outbox-relay-ship.yaml`](jobs/outbox-relay-ship.yaml)
- [`jobs/outbox-relay-expedition.yaml`](jobs/outbox-relay-expedition.yaml)

## Rollout (requires Azure credentials & maintainer approval)

1. Build and push the shared image from the repository root:
   ```sh
   docker build -f workers/outbox-relay/Dockerfile -t "${OUTBOX_RELAY_IMAGE}" .
   docker push "${OUTBOX_RELAY_IMAGE}"
   ```
2. Substitute `${ACA_ENVIRONMENT_ID}`, `${OUTBOX_RELAY_IMAGE}`, `${RABBITMQ_URL}`, and the per-service `${*_DATABASE_URL}` values, then apply each job independently:
   ```sh
   for svc in user daily ship expedition; do
     envsubst < "deploy/aca/jobs/outbox-relay-${svc}.yaml" > "/tmp/outbox-relay-${svc}.rendered.yaml"
     az containerapp job create \
       --name "outbox-relay-${svc}" \
       --resource-group "${AZURE_RESOURCE_GROUP}" \
       --yaml "/tmp/outbox-relay-${svc}.rendered.yaml"
   done
   ```
