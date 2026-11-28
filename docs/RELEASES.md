# Releases

A release is a git tag plus a title, markdown notes and optional uploaded files (binaries, checksums, ...). The **Releases** tab of a repository lists them newest first; every release also offers *Source code (zip)* and *(tar.gz)* generated from the tag.

## Using the web UI

- **Create**: Releases → *New release* (or *Create release* on the Tags page). Enter a tag name and either
  - a **new tag**: pick the target (branch, tag or commit id; empty = default branch), the tag is created when you publish; or
  - tick **Use existing tag** to release a tag that is already there. An existing tag name without that box is rejected.
- Mark it **pre-release** (never the "Latest" one) or **draft** (visible to people with write access only; publishing it later sets the date).
- Attach files in the same form (several at once) or later via **Edit**. File names must be unique within a release; paths in names are stripped. Limit: 2 GiB per upload request.
- **Edit** changes title, notes, flags and files, not the tag. **Delete release** keeps the git tag unless you tick *Also delete the git tag*.
- `/<owner>/<repo>/releases/latest` redirects to the newest published, non-draft, non-pre-release release.
- Each asset shows its size, download count and SHA-256 (tooltip). Downloads are always served as attachments.

Permissions: reading releases needs read access (anonymous visitors only on public repos when the admin allowed anonymous read; private repos answer 404 to strangers); drafts, creating, editing, deleting and uploading need write access. Archived repositories are read-only. Retention cleanup never touches releases.

## Source archives

`GET /<owner>/<repo>/archive/<ref>.zip` and `.tar.gz` stream `git archive` of a branch, tag or commit (read access). Entries are prefixed `<repo>-<ref>/` (slashes in the ref become `-`). The repository home's **Code** menu has a *Download ZIP* button.

## Publishing from CI

Create a personal access token with the `repo:write` scope (Settings → Tokens) and store it as a **masked** CI variable (Settings → CI), e.g. `RELEASE_TOKEN`; the user name goes in a variable too. Then upload from a tag pipeline:

```yaml
release:
  stage: deploy
  rules:
    - if: '$CI_COMMIT_TAG'
  script:
    - go build -o app ./...
    - >
      curl -fsS -u "$RELEASE_USER:$RELEASE_TOKEN"
      -F "file=@app;filename=app-linux-amd64"
      "$CI_SERVER_URL/$CI_PROJECT_PATH/releases/tag/$CI_COMMIT_TAG/assets"
```

`POST /<owner>/<repo>/releases/tag/<tag>/assets` is the upload endpoint; the release for the tag must exist (create it once in the UI, or leave it as a draft that CI fills and a human publishes). It accepts

- multipart form data: `curl -u user:PAT -F file=@app https://host/<o>/<r>/releases/tag/<tag>/assets` (several `-F file=@...` allowed; `;filename=` renames), or
- a raw body: `curl -u user:PAT --data-binary @app "https://host/<o>/<r>/releases/tag/<tag>/assets?name=app"`.

Authentication is HTTP Basic: user name + a PAT with `repo:write`, or user name + account password (per-IP rate limited, like git over HTTPS). Token callers send no session cookie, so no CSRF token is needed; requests carrying a session cookie must still send the CSRF token. Success is `201` with a JSON list of `{name, size, sha256}`; errors are plain text (`401` bad credentials, `403` token lacks `repo:write` or no write access, `404` unknown release, `422` duplicate name, too large or bad input).

Only the assets endpoint accepts Basic auth. `CI_JOB_TOKEN` is read-only and cannot upload.

## Storage

Rows live in `releases` / `release_assets`; files in `<DataDir>/releases/<repo_id>/<release_id>/<asset_id>` (included in the `/data` backup). Deleting a release or its repository removes the files. Behind a reverse proxy allow big bodies (`client_max_body_size 0`, `proxy_request_buffering off`, see DEPLOY.md).
