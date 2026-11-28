# CI/CD reference

Pipelines are defined in `.gitpit-ci.yml` at the root of the repository (a GitLab-compatible subset). Check a file on the **CI lint** page before pushing.

## Quick example

```yaml
stages: [build, test, deploy]

variables:
  GO_VERSION: "1.23"

default:
  image: golang:${GO_VERSION}-alpine

build:
  stage: build
  script:
    - go build -o app ./...
  artifacts:
    paths: [app]
    expire_in: 1 week

test:
  stage: test
  script: go test ./...
  cache:
    key: go-mod
    paths: [/go/pkg/mod]

deploy:
  stage: deploy
  script: ./deploy.sh
  rules:
    - if: '$CI_COMMIT_BRANCH == $CI_DEFAULT_BRANCH'
      when: manual
  environment: production
```

Any keyword not listed below fails the pipeline at creation, with the key and line in the error message.

## When pipelines run

| Trigger | `CI_PIPELINE_SOURCE` |
|---|---|
| Push to a branch, or a new tag | `push` |
| Merge request created or updated (not anonymous ones) | `merge_request_event` |
| **Run pipeline** button (optional variables) | `web` |

Anonymous merge requests never start a pipeline automatically. A user with write access starts one by hand; it runs without masked or protected variables. Scheduled pipelines are not supported.

## Top-level keywords

| Keyword | Meaning |
|---|---|
| `stages` | Ordered list of stage names. Default: `build`, `test`, `deploy`. |
| `variables` | Variables for every job (`KEY: value`). |
| `default` | Defaults for all jobs: `image`, `before_script`, `after_script`, `tags`. |
| `workflow: rules` | Decides whether the whole pipeline is created (same rule syntax as jobs). If no rule matches, no pipeline is created. |
| `include: local` | Include another YAML file from the same repository (`include: {local: path/to/file.yml}` or a list). Paths stay inside the repo; remote, template and project includes are not supported. |

## Job keywords

| Keyword | Meaning |
|---|---|
| `stage` | Stage the job belongs to. |
| `image` | Docker image (docker executor) or the name of a base image in `/data/vm/images` (vm executor). |
| `script` | Commands to run: a string or a list. Required. |
| `before_script`, `after_script` | Run before `script` (same shell) and after it (separate step, always runs). |
| `variables` | Job-level variables; they override global and `default` ones. `$VAR` and `${VAR}` are expanded. |
| `tags` | A runner must offer all of these tags to take the job. |
| `needs` | List of job names that must finish first (DAG). Plain names only. A job with `needs: []` starts right away. Jobs without `needs` follow stage order. |
| `rules` | List of `if`, `changes`, `when` conditions; the first match decides. See below. |
| `when` | `on_success` (default), `on_failure`, `always`, `manual`. |
| `allow_failure` | If true, a failure does not fail the pipeline. Manual jobs are `allow_failure: true` by default. |
| `timeout` | For example `90m`, `1h30m`, `1 hour 30 minutes`. Bare seconds are not accepted. |
| `retry` | Number of automatic retries (integer). |
| `artifacts` | `paths`, `expire_in`, `when`. Collected as a zip after the job; later jobs get the artifacts of the jobs they depend on. |
| `cache` | `key`, `paths`. Restored before and saved after the job. |
| `services` | Extra containers on the job's network (docker executor only). Reachable by image name or `alias`. |
| `parallel` | Integer N: runs N copies named `name 1/N` ... `name N/N` with `CI_NODE_INDEX` and `CI_NODE_TOTAL`. |
| `environment` | Environment name, shown in the UI only. |
| `executor` | **Gitpit extension:** `docker` (default) or `vm`. |
| `registry_push` | **Gitpit extension:** `{artifact: image.tar, image: [sub/path][:tag]}` or a list. After the job succeeds the server imports the `docker save` / OCI tar from the job's artifacts into this repo's container registry (default tag `$CI_COMMIT_SHORT_SHA`). Needs `artifacts: paths`. Failures are written to the job log. |
| `extends` | Inherit from a hidden job or another job. The child's keys replace the parent's; `variables` are merged key by key. |

Jobs whose name starts with `.` are hidden: they are never run and only serve as templates for `extends`.

## Rules and expressions

```yaml
rules:
  - if: '$CI_COMMIT_BRANCH == "master" && $CI_PIPELINE_SOURCE == "push"'
  - changes: ["src/**/*.go", "go.mod"]
    when: manual
  - when: never      # last rule: nothing matched above
```

`if` supports exactly: `$VAR`, string literals (`'x'` or `"x"`), `==`, `!=`, `=~ /regex/`, `!~ /regex/`, `&&`, `||` and parentheses. A bare `$VAR` is true when set and non-empty. Anything else is a syntax error.

`changes` takes glob patterns (`*`, `**`, `?`) matched against the files changed by the push. `when` inside a rule can be `on_success`, `on_failure`, `always`, `manual` or `never`.

## Predefined variables

`CI`, `CI_PIPELINE_ID`, `CI_PIPELINE_SOURCE`, `CI_JOB_ID`, `CI_JOB_NAME`, `CI_JOB_STAGE`, `CI_JOB_TOKEN`, `CI_COMMIT_SHA`, `CI_COMMIT_SHORT_SHA`, `CI_COMMIT_BRANCH`, `CI_COMMIT_TAG`, `CI_COMMIT_REF_NAME`, `CI_COMMIT_MESSAGE`, `CI_DEFAULT_BRANCH`, `CI_PROJECT_NAME`, `CI_PROJECT_PATH`, `CI_PROJECT_DIR`, `CI_REPOSITORY_URL` (includes the job token), `CI_SERVER_URL`, `CI_MERGE_REQUEST_IID`, `CI_MERGE_REQUEST_SOURCE_BRANCH_NAME`, `CI_MERGE_REQUEST_TARGET_BRANCH_NAME`, `CI_NODE_INDEX`, `CI_NODE_TOTAL`, `CI_REGISTRY`, `CI_REGISTRY_IMAGE`, `CI_REGISTRY_USER`, `CI_REGISTRY_PASSWORD`.

`CI_JOB_TOKEN` is valid only while the job runs and can only fetch this repository (`git push` is refused) and pull/push the container images of this repository. `CI_REGISTRY_PASSWORD` is the same token (masked in logs); `CI_REGISTRY_IMAGE` is `host/owner/repo` in lowercase, e.g. `docker login -u $CI_REGISTRY_USER -p $CI_REGISTRY_PASSWORD $CI_REGISTRY`.

## Secrets: CI variables

Repository admins add variables under **Settings → CI**:

- **Masked**: the value is replaced by `[MASKED]` in job logs and is never shown again in the UI.
- **Protected**: only available to pipelines on the default branch or on a protected branch.

Values are stored encrypted.

## Releases

A tag pipeline can attach files to the release of its tag (create the release first, as a draft if a person should publish it). Put a personal access token with `repo:write` in a **masked** CI variable and upload with curl:

```yaml
release:
  rules:
    - if: '$CI_COMMIT_TAG'
  script:
    - curl -fsS -u "$RELEASE_USER:$RELEASE_TOKEN" -F "file=@app" "$CI_SERVER_URL/$CI_PROJECT_PATH/releases/tag/$CI_COMMIT_TAG/assets"
```

`CI_JOB_TOKEN` cannot upload. See `docs/RELEASES.md`.

## Runners and executors

- **docker**: every job runs in a fresh container from `image`, in a private network with its `services`. The repo is cloned (depth 20) into `/builds/<owner>/<repo>`. Jobs never get the Docker socket. Cache and artifacts need `tar` in the image.
- **vm**: every job boots a throw-away QEMU VM from a base image in `/data/vm/images` and runs over SSH. The image needs cloud-init, bash, sudo and git. Cache, artifacts and `services` are not supported on the vm executor.
- The built-in runner is configured with `GITPIT_BUILTIN_RUNNER`. Extra machines run the `gitpit-runner` binary; admins and repo admins create registration tokens (instance-wide under **Admin → Runners**, per repository under **Settings → CI**).

## Limits and differences from GitLab

- Only the keywords above exist. `trigger`, `release`, `coverage`, `dependencies`, `resource_group`, `only`/`except`, remote includes and schedules are not supported.
- `artifacts: when` is accepted, but artifacts and cache are only saved when the job succeeds.
- `needs` takes job names only (no `artifacts:` or `optional:` options). A need pointing at a job excluded by rules is ignored.
- `rules: changes` uses simple globs only.
- A job is stopped when it exceeds its timeout, or about 2 minutes after its runner stops reporting; it is then retried if `retry` allows.
- Job logs and artifacts are deleted after the retention period set by the admin (default 90 days).
