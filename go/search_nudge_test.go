package main

import (
 "bytes"
 "crypto/sha256"
 "encoding/json"
 "fmt"
 "strings"
 "testing"
)

const testSearchReminder = "Stop searching. Call lean_check({}) now on any unchecked edit. Otherwise take one small step with edit_file, then call lean_check({}) even with open goals. Fix errors and region warnings. Use finish with status proved only after accepted: true on this proof. If blocked, finish as stuck and explain why."

func searchNudgeRequests(t *testing.T, settings map[string]string) [][]byte {
 t.Helper()
 var rules []fakeRule
 for i:=1;i<=11;i++ { rules=append(rules, fakeRule{Turn:i, Tool:"bash", Arguments:json.RawMessage(`{"command":"cat Proof.lean"}`)}) }
 rules=append(rules, fakeRule{Turn:12, Tool:"finish", Arguments:json.RawMessage(`{"status":"stuck"}`)})
 return captureProofRequests(t, func(o *runOptions){o.maxTurns=12; applyLegacySpecFlags(o,settings)},rules)
}
func TestRunSearchNudge(t *testing.T) {
 requests:=searchNudgeRequests(t,map[string]string{"search-nudge":"5"})
 m:=requestMessages(t,requests[5]); if len(m)<2 || m[len(m)-2].Role!="tool" || m[len(m)-1].Role!="user" || m[len(m)-1].Content!=testSearchReminder {t.Fatalf("request 6 has no reminder after turn-5 tool result")}
 for i:=6;i<11;i++ {if n:=strings.Count(string(requests[i]),testSearchReminder); n!=1 {t.Fatalf("request %d has %d reminders",i+1,n)}}
}
func TestRunSearchNudgeOff(t *testing.T) {
 a:=searchNudgeRequests(t,nil); b:=searchNudgeRequests(t,map[string]string{"search-nudge":"0"})
 if !bytes.Equal(bytes.Join(a,[]byte("\n")),bytes.Join(b,[]byte("\n"))) {t.Fatal("off request bodies differ")}
 joined:=bytes.Join(a,[]byte("\n")); if bytes.Contains(joined,[]byte(testSearchReminder)){t.Fatal("unexpected reminder")}; t.Log(fmt.Sprintf("requests_sha=%x",sha256.Sum256(joined)))
}
