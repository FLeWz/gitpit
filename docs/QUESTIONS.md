# Open questions

## M10: who may approve, who may push to refs/for
- Chose: approving needs **write** access (readers can open MRs and comment); pushing to `refs/for/*` needs write access because git-receive-pack is write-gated in githttp/gitssh. Readers use the web form. Reversible: relax in `mr.Approve`, and in githttp allow read-only users to `receive-pack` with a pre-receive that only permits `refs/for/*`.
- Chose: a push without `-o topic=` always opens a new MR (the server cannot know the local branch name). Reversible in `procreceive.go`.

## M10b: anonymous MRs
- Chose: `POST .../anon` re-renders the page (no PRG redirect) so the token never appears in a redirect URL; a browser refresh re-submits the comment. Reversible: switch the token to a short-lived cookie and redirect.
- Chose: moderation reject deletes the MR (spam), "bulk close" keeps it. Reversible in `mr.Moderate`.
- Chose: only MR creation counts toward the per-IP hourly limit, updates with a valid token do not.
- Chose: pending MR heads are fetchable by logged-in readers who know the iid (see CHANGELOG limits); moving pending heads to a hidden ref namespace would fix it at the cost of moving refs on approval.
