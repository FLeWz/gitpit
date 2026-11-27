package web

import (
	"strings"
	"testing"
)

func TestIcon(t *testing.T) {
	got := string(icon("repo", 20))
	for _, want := range []string{`class="octicon octicon-repo"`, `aria-hidden="true"`, `fill="currentColor"`, `width="20"`, "<path"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %s in %s", want, got)
		}
	}
	if icon("no-such-icon") != "" {
		t.Error("unknown icon must render nothing")
	}
	for _, n := range strings.Fields("repo repo-forked issue-opened issue-closed git-pull-request git-merge git-branch tag code file file-directory file-code search gear plus bell person sign-out sign-in key shield check x clock play sync trash pencil copy download history graph workflow rocket server terminal link-external chevron-down chevron-right kebab-horizontal comment comment-discussion tools lock globe star eye law home three-bars info alert stop skip dot-fill circle check-circle-fill x-circle-fill pulse package container beaker") {
		if icon(n) == "" {
			t.Errorf("icon %s missing", n)
		}
	}
}
