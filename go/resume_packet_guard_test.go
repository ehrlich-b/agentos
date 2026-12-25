package main

import (
 "os"
 "path/filepath"
 "testing"
)

func TestResumePacketFiles(t *testing.T) {
 out := t.TempDir()
 packet := filepath.Join(out, "packets", "golden")
 if err := os.MkdirAll(packet, 0755); err != nil { t.Fatal(err) }
 for name, data := range map[string]string{"meta.json": `{"verdict":"kernel_checked"}`, "check.json": `{"accepted":true,"outcome":"accepted"}`} {
  if err := os.WriteFile(filepath.Join(packet, name), []byte(data), 0644); err != nil { t.Fatal(err) }
 }
 if completeProofPacket(out, "golden") { t.Fatal("recovered golden without proof files") }
}
