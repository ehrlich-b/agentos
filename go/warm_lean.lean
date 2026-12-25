import Lean.Elab.Frontend
import Lean.Data.Json.FromToJson

open Lean Language

private structure Request where
  id : String
  text : String
  axioms : Bool
  deriving FromJson

private structure Reply where
  id : String
  output : String
  code : Nat
  rssKiB : Nat
  deriving ToJson

private def rssKiB : IO Nat := do
  let status ← IO.FS.readFile "/proc/self/status"
  for line in status.splitOn "\n" do
    if line.startsWith "RssAnon:" then
      let some size := ((line.drop 8).toString.splitOn " ").findSome? (·.trimAscii.toString.toNat?)
        | break
      if size > 0 then return size
  throw (IO.userError "Lean worker anonymous RSS is unavailable")

private def withCheckStreams (action : IO α) : IO (String × α) := do
  let input ← IO.mkRef { : IO.FS.Stream.Buffer }
  let output ← IO.mkRef { : IO.FS.Stream.Buffer }
  let stream := IO.FS.Stream.ofBuffer output
  let write := fun (data : ByteArray) => do
    if (← output.get).pos + data.size > 1024 * 1024 then
      IO.Process.exit 1
    stream.write data
  let bounded := { stream with write, putStr := fun str => write str.toUTF8 }
  let result ← IO.withStdin (IO.FS.Stream.ofBuffer input) <|
    IO.withStdout bounded <| IO.withStderr bounded action
  return (String.fromUTF8Lossy (← output.get).data, result)

private unsafe def check (req : Request) (old : Option Lean.InitialSnapshot) :
    IO (Reply × Lean.InitialSnapshot) := do
  -- The CLI uses _stdin for a check file outside the project root. Keep the
  -- virtual filename fixed so positions in reused diagnostics remain valid.
  let input := Parser.mkInputContext req.text "Check.lean"
  let opts := Elab.async.set (warningAsError.set {} false) true
  let (output, (snapshot, failed)) ← withCheckStreams do
    let snapshot ← Lean.process (fun header => do
      -- Lean clears the initializer flag after an import. Header trivia
      -- edits can make the frontend reload imports in the same process.
      enableInitializersExecution
      pure (.ok {
        imports := header.imports
        isModule := header.isModule
        mainModuleName := `_stdin
        opts
      })) old { toInputContext := input }
    let failed ← (toSnapshotTree snapshot).runAndReport opts
    return (snapshot, failed || (Lean.waitForFinalCmdState? snapshot).isNone)
  return (⟨req.id, output, if failed then 1 else 0, ← rssKiB⟩, snapshot)

unsafe def main : IO Unit := do
  let stdin ← IO.getStdin
  let stdout ← IO.getStdout
  let mut previous := none
  repeat
    let line ← stdin.getLine
    if line.isEmpty then break
    let req : Request ← IO.ofExcept (Json.parse line >>= fromJson?)
    let (reply, snapshot) ← check req previous
    -- The augmented axiom file is always derived from the current check.
    -- Retain only its unaugmented snapshot for the next proof edit.
    unless req.axioms do
      previous := some snapshot
    stdout.putStrLn (toJson reply).compress
    stdout.flush
