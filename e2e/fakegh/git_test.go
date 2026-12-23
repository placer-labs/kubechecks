package main

import "testing"

func TestGitArgumentsAreValidated(t *testing.T) {
	for _, ref := range []string{"main", "e2e/pr-1", "release-1.2"} {
		if err := validRef(ref); err != nil {
			t.Errorf("validRef(%q) = %v, want nil", ref, err)
		}
	}
	for _, ref := range []string{"", "--upload-pack=touch /tmp/x", "-b", "main..other", "main;id", "a b"} {
		if validRef(ref) == nil {
			t.Errorf("validRef(%q) = nil, want an error", ref)
		}
	}
	for _, sha := range []string{"", "abc", "--output=/tmp/x", "ABCDEF0123456789abcdef0123456789abcdef01"} {
		if validSHA(sha) == nil {
			t.Errorf("validSHA(%q) = nil, want an error", sha)
		}
	}
	for _, p := range []string{"../etc/passwd", "/etc/passwd", "-x", "a,b", "a\nb", ""} {
		if validPath(p) == nil {
			t.Errorf("validPath(%q) = nil, want an error", p)
		}
	}
	if err := validPath("apps/plain/configmap.yaml"); err != nil {
		t.Errorf("validPath: %v", err)
	}
}
