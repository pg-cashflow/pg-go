package postgres

import (
	"crypto/sha256"
	"encoding/hex"
	"testing"
)

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func TestMigrationChecksumsCanonicalLFAndLegacyCRLF(t *testing.T) {
	lfSQL := "CREATE TABLE sample (\n  id INT PRIMARY KEY\n);\n"
	crlfSQL := "CREATE TABLE sample (\r\n  id INT PRIMARY KEY\r\n);\r\n"
	modifiedSQL := "CREATE TABLE sample (\n  id BIGINT PRIMARY KEY\n);\n"

	wantLF := sha256Hex(lfSQL)
	wantCRLF := sha256Hex(crlfSQL)
	wantModified := sha256Hex(modifiedSQL)

	rawFromLF, lfFromLF, crlfFromLF := migrationChecksums([]byte(lfSQL))
	rawFromCRLF, lfFromCRLF, crlfFromCRLF := migrationChecksums([]byte(crlfSQL))

	// Canonical LF checksum must be identical regardless of OS line endings so new INSERTs match everywhere.
	if lfFromLF != wantLF {
		t.Fatalf("lfFromLF = %s, want %s", lfFromLF, wantLF)
	}
	if lfFromCRLF != wantLF {
		t.Fatalf("lfFromCRLF = %s, want %s", lfFromCRLF, wantLF)
	}
	if crlfFromLF != wantCRLF || crlfFromCRLF != wantCRLF {
		t.Fatalf("crlf checksums mismatch: got (%s, %s), want %s", crlfFromLF, crlfFromCRLF, wantCRLF)
	}

	// Cross-platform compatibility: LF file accepts LF and legacy CRLF DB checksums.
	if !matchesMigrationChecksum(wantLF, rawFromLF, lfFromLF, crlfFromLF) {
		t.Fatal("LF file should accept applied LF checksum")
	}
	if !matchesMigrationChecksum(wantCRLF, rawFromLF, lfFromLF, crlfFromLF) {
		t.Fatal("LF file should accept legacy applied CRLF checksum")
	}

	// Cross-platform compatibility: CRLF file accepts LF and legacy CRLF DB checksums.
	if !matchesMigrationChecksum(wantLF, rawFromCRLF, lfFromCRLF, crlfFromCRLF) {
		t.Fatal("CRLF file should accept applied LF checksum")
	}
	if !matchesMigrationChecksum(wantCRLF, rawFromCRLF, lfFromCRLF, crlfFromCRLF) {
		t.Fatal("CRLF file should accept legacy applied CRLF checksum")
	}

	// Integrity gate: genuine SQL changes must fail validation for both LF and CRLF files.
	if matchesMigrationChecksum(wantModified, rawFromLF, lfFromLF, crlfFromLF) {
		t.Fatal("LF file must reject modified SQL checksum")
	}
	if matchesMigrationChecksum(wantModified, rawFromCRLF, lfFromCRLF, crlfFromCRLF) {
		t.Fatal("CRLF file must reject modified SQL checksum")
	}
	if matchesMigrationChecksum("0000000000000000000000000000000000000000000000000000000000000000", rawFromLF, lfFromLF, crlfFromLF) {
		t.Fatal("must reject arbitrary mismatched checksum")
	}
}
