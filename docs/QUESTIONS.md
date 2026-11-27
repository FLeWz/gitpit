# Open questions

## M10: who may approve, who may push to refs/for
- Chose: approving needs **write** access (readers can open MRs and comment); pushing to `refs/for/*` needs write access because git-receive-pack is write-gated in githttp/gitssh. Readers use the web form. Reversible: relax in `mr.Approve`, and in githttp allow read-only users to `receive-pack` with a pre-receive that only permits `refs/for/*`.
- Chose: a push without `-o topic=` always opens a new MR (the server cannot know the local branch name). Reversible in `procreceive.go`.
