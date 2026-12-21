# Applying a tenant config (deploy/*.tenant.yaml)

A tenant document is a pmcluster **CONFIG object**, not an app — `deploy.yml`
skips `*.tenant.yaml`. Editing the repo file changes nothing until it is written
into the config store and the stack is redeployed (manifests carry the config
hash).

## From the operator's machine, through the HTTP API

No cluster key in CI secrets, no `tenant-config.yml` workflow: a key held by a
runner can be used by anyone who can dispatch a workflow, and the tenant document
is the whole policy of production (plugins, schemas, refs). Use the key file on
the operator's machine: `~/.pmcluster-api-key` (0600), base
`https://pmcluster.nextrum-sy.com/api`.

```bash
KEY=$(cat ~/.pmcluster-api-key)
NAME=hallak_tenant            # or test_erp_tenant, property_erp_tenant
FILE=deploy/hallak.tenant.yaml

# 1. read the stored document (JSON envelope: content, hash, version)
curl -fsS -H "Authorization: Bearer $KEY" \
  "https://pmcluster.nextrum-sy.com/api/configs/$NAME" > /tmp/cur.json
python3 - <<'PY' > /tmp/cur.yaml
import json; print(json.load(open("/tmp/cur.json"))["content"], end="")
PY
diff -u /tmp/cur.yaml "$FILE"

# 2. validate what boot requires first (nx-common tenantconfig.Load):
#    top-level version, plugins, refs, schemas — and unique plugin ids.
#    (hallak has no `register` plugin and boots fine without it.)

# 3. write only when you mean to (old content is pushed to config history)
python3 -c 'import json,sys; json.dump({"content": open(sys.argv[1]).read()}, sys.stdout)' \
  "$FILE" > /tmp/body.json
curl -fsS -X PUT -H "Authorization: Bearer $KEY" -H "Content-Type: application/json" \
  --data-binary @/tmp/body.json \
  "https://pmcluster.nextrum-sy.com/api/configs/$NAME"

# 4. verify, then redeploy so the manifest picks up the new hash
curl -fsS -H "Authorization: Bearer $KEY" \
  "https://pmcluster.nextrum-sy.com/api/configs/$NAME" > /tmp/after.json
# compare content with $FILE, then push / run Deploy and check /health
```

## Traps

- The self-hosted GitHub runners have **no `pmcluster` CLI** on PATH and cannot
  reach `127.0.0.1:9090`; any workflow step calling the CLI fails with
  `command not found`. Don't "fix" it by putting the API key in repo secrets.
- `PUT /api/configs/{name}` takes a JSON body `{"content": "..."}`, not the raw
  YAML.
- A config change is read at **boot**: after the PUT, re-run Deploy (manifests
  re-render with the new config hash) and check `/health`.
- `/api/configs` names seen so far: `hallak_tenant` (id 39), `test_erp_tenant`
  (id 34), `property_erp_tenant` (id 37), `property_management_tenant`.
- Old validators demanded a `register` plugin or parsed only `- id: x`; both
  were wrong — real documents are inline `- {id: x, ...}` and a tenant without
  register is valid.
