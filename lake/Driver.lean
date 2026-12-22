/- Critical-path scheduling for the stock Lake frontend. The adapter owns
target resolution, artifact selection, tool execution and cache integration. -/
import LakeAdapter

open Lake Lean System Cuenca

structure Graph where
  mods : NameMap ProjectModule := {}
  deps : NameMap (Array ProjectModule) := {}
  users : NameMap (Array Name) := {}
  pending : NameMap Nat := {}
  ready : Array Name := #[]

def discover (roots : Array ProjectModule) : FetchM Graph := do
  let mut g : Graph := {}
  let mut ids : Std.HashSet String := {}
  let mut todo := roots
  for mod in roots do discard (requestImports mod)
  while let some m := todo.back? do
    todo := todo.pop
    if let some other := g.mods.find? m.name then
      unless other.pkg.keyName == m.pkg.keyName do error s!"ambiguous module {m.name}"
      continue
    if ids.contains (label m) then error s!"ambiguous job id {label m}"
    ids := ids.insert (label m)
    let deps ← (← requestImports m).await
    let mut users := g.users
    for dep in deps do
      users := users.insert dep.name (((users.find? dep.name).getD #[]).push m.name)
      todo := todo.push dep
    g := {mods := g.mods.insert m.name m, deps := g.deps.insert m.name deps, users
          pending := g.pending.insert m.name deps.size
          ready := if deps.isEmpty then g.ready.push m.name else g.ready}
  return g

-- Longest downstream path, using the supplied profile when available.
def ranks (g : Graph) (profile : Json) : FetchM (NameMap Nat) := do
  let .ok _ := profile.getObj? | error "critical-path profile must be an object"
  let mut count := g.pending
  let mut order := g.ready
  let mut i := 0
  while h : i < order.size do
    let name := order[i]
    i := i + 1
    for user in (g.users.find? name).getD #[] do
      let n := (count.find? user).getD 0
      count := count.insert user (n - 1)
      if n == 1 then order := order.push user
  unless order.size == g.mods.size do error "cycle"
  let mut result : NameMap Nat := {}
  for name in order.reverse do
    let weight ← match profile.getObjVal? name.toString with
      | .error _ => pure 3000
      | .ok val => match val.getNat? with
        | .ok n => pure (max 1 n)
        | .error _ => error "invalid weight"
    let tail := ((g.users.find? name).getD #[]).foldl
      (fun a b => max a ((result.find? b).getD 0)) 0
    result := result.insert name (weight + tail)
  return result

def evaluate (limit : Nat) (profile : Json) (roots : Array ProjectModule)
    (submit : Submit) : FetchM (Job Unit) := do
  let g ← discover roots
  let priority ← ranks g profile
  let rank := fun n => (priority.find? n).getD 0
  let mut ready : Std.TreeSet (Nat × Name) (fun a b => if a.1 == b.1 then Name.quickCmp a.2 b.2 else compare a.1 b.1) := {}
  for name in g.ready do ready := ready.insert (rank name, name)
  let mut pending := g.pending
  let mut active : List (Name × Task Name × OpaqueJob) := []
  let mut jobs := #[]
  while !ready.isEmpty || !active.isEmpty do
    while active.length < limit && !ready.isEmpty do
      let entry@(_, name) := ready.max!
      ready := ready.erase entry
      let some m := g.mods.find? name | error "missing module"
      let (job, pack) ← submit m ((g.deps.find? name).getD #[])
      jobs := jobs.push pack
      active := (name, job.task.map (fun _ => name) (sync := true), job) :: active
    let ts := active.map (·.2.1)
    if h : ts.length > 0 then
      let name ← IO.waitAny ts h
      let some (_, _, job) := active.find? (·.1 == name) | error "missing job"
      active := active.filter (·.1 != name)
      if (← job.wait?).isNone then continue
      for user in (g.users.find? name).getD #[] do
        let n := (pending.find? user).getD 0
        pending := pending.insert user (n - 1)
        if n == 1 then ready := ready.insert (rank user, user)
  return Job.mixArray jobs

def main (args : List String) : IO Unit := do
  let some limit := ((← IO.getEnv "LAKE_CRITICAL_PATH_SLOTS").getD "2").toNat?
    | throw <| IO.userError "invalid slots"
  if limit == 0 then throw <| IO.userError "zero slots"
  let profile ← match ← IO.getEnv "LAKE_CRITICAL_PATH_PROFILE" with
    | none => pure (Json.mkObj [])
    | some path => IO.ofExcept <| Json.parse (← IO.FS.readFile path)
  runFrontend args (evaluate limit profile)
