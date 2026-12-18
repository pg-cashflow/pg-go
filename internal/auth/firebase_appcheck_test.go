package auth

import "testing"

func TestFirebaseVerifier_CheckAllowedAppID(t *testing.T) {
	v := &FirebaseVerifier{}
	v.SetAllowedAppIDs([]string{"1:346938352769:web:8c827d9c4c38b523845980"}, true)

	if err := v.checkAllowedAppID("1:346938352769:web:8c827d9c4c38b523845980"); err != nil {
		t.Fatalf("expected approved App ID to pass, got: %v", err)
	}
	if err := v.checkAllowedAppID("1:346938352769:web:unapproved"); err == nil {
		t.Fatalf("expected unapproved App ID to fail")
	}
	if err := v.checkAllowedAppID(""); err == nil {
		t.Fatalf("expected empty App ID to fail")
	}

	vStrictEmpty := &FirebaseVerifier{}
	vStrictEmpty.SetAllowedAppIDs(nil, true)
	if err := vStrictEmpty.checkAllowedAppID("1:346938352769:web:8c827d9c4c38b523845980"); err == nil {
		t.Fatalf("expected strict mode with empty allowlist to fail closed")
	}
}
