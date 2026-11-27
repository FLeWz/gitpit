# Open questions

## M10: who may approve, who may push to refs/for
- Chose: approving needs **write** access (readers can open MRs and comment); pushing to `refs/for/*` needs write access because git-receive-pack is write-gated in githttp/gitssh. Readers use the web form. Reversible: relax in `mr.Approve`, and in githttp allow read-only users to `receive-pack` with a pre-receive that only permits `refs/for/*`.
- Chose: a push without `-o topic=` always opens a new MR (the server cannot know the local branch name). Reversible in `procreceive.go`.

## M10b: anonymous MRs
- Chose: `POST .../anon` re-renders the page (no PRG redirect) so the token never appears in a redirect URL; a browser refresh re-submits the comment. Reversible: switch the token to a short-lived cookie and redirect.
- Chose: moderation reject deletes the MR (spam), "bulk close" keeps it. Reversible in `mr.Moderate`.
- Chose: only MR creation counts toward the per-IP hourly limit, updates with a valid token do not.
- Resolved, accepted by design: MR heads under `refs/merge-requests/*`, pending anonymous ones included, are fetchable by anyone with read access, so changes can be inspected with plain git (DESIGN-IDEA §8.2). The MR page shows the fetch command.
