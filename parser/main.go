// Parse only. This helper imports no shell interpreter and executes no commands.
package main

import (
 "encoding/json"
 "fmt"
 "os"
 "reflect"
 "strings"
 "mvdan.cc/sh/v3/syntax"
)
func encode(v reflect.Value) any {
 if !v.IsValid() { return nil }
 if v.Kind()==reflect.Interface || v.Kind()==reflect.Pointer {
  if v.IsNil() { return nil }; return encode(v.Elem())
 }
 switch v.Kind() {
 case reflect.Struct:
  t:=v.Type(); if t.Name()=="Pos" { return nil }
  m:=map[string]any{"type":t.Name()}
  for i:=0;i<v.NumField();i++ {
   f:=t.Field(i); if !f.IsExported() || strings.HasSuffix(f.Name,"Pos") { continue }
   value:=v.Field(i)
   if value.CanInterface() {
    if s,ok:=value.Interface().(fmt.Stringer);ok && value.Kind()!=reflect.Struct && value.Kind()!=reflect.Pointer {m[f.Name]=s.String();continue}
   }
   m[f.Name]=encode(value)
  }; return m
 case reflect.Slice:
  a:=[]any{};for i:=0;i<v.Len();i++ {a=append(a,encode(v.Index(i)))};return a
 case reflect.String: return v.String()
 case reflect.Bool:return v.Bool()
 case reflect.Int,reflect.Int8,reflect.Int16,reflect.Int32,reflect.Int64:return v.Int()
 case reflect.Uint,reflect.Uint8,reflect.Uint16,reflect.Uint32,reflect.Uint64:return v.Uint()
 }; return nil
}
func main(){
 var source string
 if err:=json.NewDecoder(os.Stdin).Decode(&source);err!=nil {fmt.Fprintln(os.Stderr,err);os.Exit(2)}
 tree,err:=syntax.NewParser(syntax.Variant(syntax.LangBash)).Parse(strings.NewReader(source),"")
 if err!=nil {json.NewEncoder(os.Stdout).Encode(map[string]any{"error":err.Error()});return}
 json.NewEncoder(os.Stdout).Encode(encode(reflect.ValueOf(tree)))
}
