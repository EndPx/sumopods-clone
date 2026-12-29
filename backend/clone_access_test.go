package main

import (
	"crypto/sha256"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestClonePilotRequiresApprovedIdentityOrVerifiedGrant(t *testing.T) {
	invite := strings.Repeat("a", 64)
	hash := sha256.Sum256([]byte(invite))
	a := &app{cloneAccess: &cloneAccess{owner: "owner", inviteHash: hash[:]}}
	r := httptest.NewRequest("POST", canonicalCloneOrigin+"/api/deployments", nil)
	if !a.pilotAllowed(r, "owner") || a.pilotAllowed(r, "ordinary") {
		t.Fatal("pilot owner should be authorized independently of an invitation")
	}
	r.Header.Set(reviewGrantHeader, strings.Repeat("b", 64))
	if a.pilotAllowed(r, "ordinary") {
		t.Fatal("invalid invitation must not grant pilot access")
	}
	r.Header.Set(reviewGrantHeader, invite)
	if !a.pilotAllowed(r, "ordinary") || a.pilotAllowed(r, "") {
		t.Fatal("verified reviewer grant still requires an authenticated account")
	}
}
