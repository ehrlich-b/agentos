import Lean.Elab.Frontend
import Lean.Elab.InfoTree

open Lean Elab

set_option Elab.async false

elab "checkInputFile" : term => do
  let file := System.FilePath.mk (← getFileName)
  return mkStrLit (file.withFileName "Check.lean").toString

-- Elaborate the original file so imports, local context and source positions
-- agree with an ordinary check. Only read goal information in the target proof.
unsafe def showSorryGoals (file : System.FilePath) (proofStart : Nat) : IO Unit := do
  let input ← IO.FS.readFile file
  let inputCtx := Parser.mkInputContext input "Check.lean"
  let (header, parserState, messages) ← Parser.parseHeader inputCtx
  enableInitializersExecution
  let (env, messages) ← Elab.processHeader header {} messages inputCtx (mainModule := `Check)
  let state ← Elab.IO.processCommands inputCtx parserState (Command.mkState env messages)
  for message in state.commandState.messages.toList do
    if message.severity == .information then
      IO.println s!"Check.lean:{message.pos.line}:{message.pos.column}: information: {← message.data.toString}"
    else
      IO.print (← message.toString)
  let mut seen : Std.HashSet Nat := {}
  for tree in state.commandState.infoState.trees do
    seen ← tree.foldInfoM (m := IO) (init := seen) fun ctx info seen => do
      let stx := info.stx
      let some start := stx.getPos? | return seen
      let some stop := stx.getTailPos? | return seen
      if start.byteIdx < proofStart || seen.contains start.byteIdx ||
          (String.Pos.Raw.extract input start stop) != "sorry" then
        return seen
      let goal ← match info with
        | .ofTacticInfo tactic =>
          let goalCtx := { ctx with mctx := tactic.mctxBefore }
          goalCtx.ppGoals tactic.goalsBefore
        | .ofTermInfo term => term.runMetaM ctx do
          let type ← Meta.inferType term.expr
          let goal ← Meta.mkFreshExprMVar type
          Meta.ppGoal goal.mvarId!
        | _ => return seen
      let pos := inputCtx.fileMap.toPosition start
      IO.println s!"Check.lean:{pos.line}:{pos.column}: information: goal at sorry\n{goal}"
      return seen.insert start.byteIdx
