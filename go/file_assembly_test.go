package main

import (
 "crypto/sha256"
 "encoding/hex"
 "encoding/json"
 "os"
 "path/filepath"
 "strings"
 "testing"
)

const assemblySkeleton = "import Init\nnamespace Fixture\ntheorem a : True := by sorry\ntheorem b : True := by sorry\nend Fixture\n"
type assemblyFixture struct { root, tasks, packets, base, env, work string }
func newAssemblyFixture(t *testing.T, suffix string) assemblyFixture {
 t.Helper(); root:=t.TempDir(); f:=assemblyFixture{root, filepath.Join(root,"tasks.jsonl"),filepath.Join(root,"packets"),filepath.Join(root,"base"),filepath.Join(root,"env"),filepath.Join(root,"work")}
 for _,p:=range []string{f.packets,f.base,f.work} { if e:=os.MkdirAll(p,0700); e!=nil {t.Fatal(e)} }; os.WriteFile(f.env,[]byte("fixture"),0600); os.WriteFile(filepath.Join(f.base,"BASE_SHA"),[]byte(testBaseSHA),0600)
 skeleton:=strings.Replace(assemblySkeleton,"end Fixture",suffix,1)
 var lines []string
 for _,x:=range []struct{id,decl,proof string}{{"b","Fixture.b","by trivial"},{"a","Fixture.a","by exact True.intro"}} {
  row:=map[string]any{"id":x.id,"project":"fixture@"+testBaseSHA,"path":"F.lean","file":skeleton,"decl":x.decl}; b,_:=json.Marshal(row); lines=append(lines,string(b))
  start,end,e:=proofRegion(skeleton,x.decl); if e!=nil {t.Fatal(e)}; region:=strings.Replace(skeleton[start:end],"by sorry",x.proof,1); edited:=skeleton[:start]+region+skeleton[end:]
  sum:=sha256.Sum256([]byte(skeleton[:start]+region+"\x00"+x.decl)); check:=map[string]any{"accepted":true,"outcome":"accepted","decl":x.decl,"sha":hex.EncodeToString(sum[:]),"base_sha":testBaseSHA,"lean_toolchain":"Lean (version test)"}; cb,_:=json.Marshal(check)
  dir:=filepath.Join(f.packets,x.id); os.MkdirAll(dir,0700); for n,v:=range map[string]string{"meta.json":`{"verdict":"kernel_checked"}`,"check.json":string(cb),"decl.lean":region,"file.lean":edited} {if e:=os.WriteFile(filepath.Join(dir,n),[]byte(v),0600); e!=nil {t.Fatal(e)}}
 }; os.WriteFile(f.tasks,[]byte(strings.Join(lines,"\n")+"\n"),0600); return f
}
func (f assemblyFixture) args() []string {return []string{"assemble-file","--tasks",f.tasks,"--packets",f.packets,"--base",f.base,"--env",f.env,"--work",f.work}}
func TestFileAssembly(t *testing.T) {
 for _,tc:=range []struct{name, want string; mutate func(*testing.T,assemblyFixture)}{
  {"missing","missing",func(t *testing.T,f assemblyFixture){os.Remove(filepath.Join(f.packets,"b","meta.json"))}},
  {"duplicate","duplicate",func(t *testing.T,f assemblyFixture){b,_:=os.ReadFile(f.tasks); lines:=strings.Split(strings.TrimSpace(string(b)),"\n"); var row map[string]any; json.Unmarshal([]byte(lines[1]),&row); row["id"]="c"; x,_:=json.Marshal(row); os.WriteFile(f.tasks,append(b,append(x,'\n')...),0600); os.Mkdir(filepath.Join(f.packets,"c"),0700); for _,n:=range []string{"meta.json","check.json","decl.lean","file.lean"} {v,_:=os.ReadFile(filepath.Join(f.packets,"a",n)); os.WriteFile(filepath.Join(f.packets,"c",n),v,0600)}}},
  {"digest","digest",func(t *testing.T,f assemblyFixture){p:=filepath.Join(f.packets,"a","check.json"); b,_:=os.ReadFile(p); var m map[string]any; json.Unmarshal(b,&m); m["sha"]="bad"; b,_=json.Marshal(m); os.WriteFile(p,b,0600)}},
  {"signature","signature",func(t *testing.T,f assemblyFixture){d:=filepath.Join(f.packets,"a"); p:=filepath.Join(d,"decl.lean"); b,_:=os.ReadFile(p); region:=strings.Replace(string(b),": True",": False",1); os.WriteFile(p,[]byte(region),0600); start,end,_:=proofRegion(assemblySkeleton,"Fixture.a"); os.WriteFile(filepath.Join(d,"file.lean"),[]byte(assemblySkeleton[:start]+region+assemblySkeleton[end:]),0600); sum:=sha256.Sum256([]byte(assemblySkeleton[:start]+region+"\x00Fixture.a")); p=filepath.Join(d,"check.json"); b,_=os.ReadFile(p); var m map[string]any; json.Unmarshal(b,&m); m["sha"]=hex.EncodeToString(sum[:]); b,_=json.Marshal(m); os.WriteFile(p,b,0600)}},
 } {t.Run(tc.name,func(t *testing.T){f:=newAssemblyFixture(t,"end Fixture"); tc.mutate(t,f); out,e:=commandDefinitionCLI(t,f.args()...); target:="Fixture.a"; if tc.name=="missing" {target="b"}; if e==nil || !strings.Contains(strings.ToLower(out),tc.want) || !strings.Contains(out,target) {t.Fatalf("expected %s diagnostic naming %s, got %v: %s",tc.want,target,e,out)} })}
}
