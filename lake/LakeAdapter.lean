/- The Lake-specific part of Cuenca's frontend. See lake/README.md for
the assumptions to verify when qualifying a new toolchain. -/
import Lake
import Lake.Load.Workspace
import Lake.CLI.Build
import CuencaCompat

open Lake Lean System

namespace Cuenca
abbrev ProjectModule := Lake.Module

def label (m : ProjectModule) := s!"{m.pkg.baseName}_{m.name}"

-- Match Lake's pre-setup ordering. Dependencies can have prerequisites
-- (e.g. ProofWidgets assets) even for a plain root library.
def requestImports (m : ProjectModule) : FetchM (Job (Array ProjectModule)) := do
  if m.lib.precompileModules then error s!"unsupported precompiled library {m.lib.name}"
  if m.pkg.isRoot && !(m.lib.config.needs.isEmpty && m.lib.extraDepTargets.isEmpty &&
      m.pkg.extraDepTargets.isEmpty) then
    error s!"unsupported generated prerequisites for {m.name}"
  discard (← m.lib.extraDep.fetch).await
  m.imports.fetch

private def store (file : FilePath) (data : Json) : IO Unit := do
  let text := data.compress
  if (← (IO.FS.readFile file).toBaseIO).toOption == some text then return
  createParentDirs file
  let tmp := file.addExtension "tmp"
  IO.FS.writeFile tmp text
  IO.FS.rename tmp file

private def node (m : ProjectModule) : FilePath :=
  Lean.modToFilePath (m.pkg.lakeDir / "dist" / "closures" / m.pkg.baseName.toString) m.name "json"

private def emptyNode (m : ProjectModule) := m.pkg.lakeDir / "dist" / "cache-pack-empty.json"

private def describe (m : ProjectModule) (deps : Array ProjectModule) : FetchM Unit := do
  let mut entries := #[]
  for dep in deps.qsort (fun a b => a.name.toString < b.name.toString) do
    let arts := (← (← (Cuenca.imports dep).fetch).await).allArts
    entries := entries.push <| Json.mkObj [("module", toJson dep.name.toString),
      ("node", toJson (node dep)), ("arts", toJson arts)]
  store (emptyNode m) <| Json.mkObj [("schema", toJson 1), ("imports", Json.arr #[])]
  store (node m) <| Json.mkObj [("schema", toJson 1), ("imports", Json.arr entries)]
  let some tmp ← IO.getEnv "TMPDIR" | error "missing scratch directory"
  let descriptor := FilePath.mk tmp / "jobs" / ((m.irPath "cuenca").toString.dropWhile (· == '/')).copy
  store descriptor <| Json.mkObj [
    ("id", toJson (label m)), ("closure", toJson (node m)), ("empty", toJson (emptyNode m)),
    ("source", toJson m.leanFile), ("olean", toJson m.oleanFile), ("ilean", toJson m.ileanFile),
    ("server", toJson m.oleanServerFile), ("private", toJson m.oleanPrivateFile),
    ("ir", toJson m.irFile), ("irsig", toJson m.irSigFile), ("c", toJson m.cFile)]

private def journal (paths : Array FilePath) : IO Unit := do
  if paths.isEmpty then return
  let some log ← IO.getEnv "LAKE_DIST_PRODUCED_LOG" | throw <| IO.userError "missing journal"
  let lines ← paths.mapM fun file => do
    -- Deferred code generation may remove a restored archive while the
    -- audit records its declared path. Only the parent has to exist.
    let some parent := file.parent | throw <| IO.userError "missing output directory"
    let some name := file.fileName | throw <| IO.userError "missing output name"
    let p := ((← IO.FS.realPath parent) / name).toString
    if p.contains '\n' || p.contains '\r' || p.utf8ByteSize >= 1048576 then
      throw <| IO.userError "invalid journal path"
    return p
  let f ← IO.FS.Handle.mk log .append
  f.lock
  try
    f.putStr ("\n" ++ String.intercalate "\n" lines.toList ++ "\n")
    f.flush
  finally f.unlock

-- The head audits the set of allowed outputs, including artifacts that
-- Lake restores without a compiler invocation. Worker reuse is independent
-- of this list.
private def recordArtifacts (arts : ModuleOutputArtifacts) : IO Unit := do
  let files := #[some arts.olean, arts.oleanServer?, arts.oleanPrivate?, some arts.ilean,
                 arts.ir?, arts.irSig?, Cuenca.cArtifact? arts, arts.bc?, arts.ltar?]
  journal (files.filterMap fun a => a.map (·.path))

private def dispatch (m : ProjectModule) (publish : Option CacheRef) (tmp : FilePath) : FetchM (OpaqueJob × OpaqueJob) := do
  let marker := tmp / (label m ++ ".compiled")
  removeFileIfExists marker
  let job ← (Cuenca.output m).fetch
  -- Record the elaboration result even if later deferred code generation
  -- fails. The stub records the outputs of code generation and packing.
  let audit : Job Unit ← if publish.isSome then do
    let elabJob ← (Cuenca.elaboration m).fetch
    elabJob.mapM fun arts => recordArtifacts arts
  else pure Job.nil
  -- Keep the pack in the final result, but let dependents start as soon
  -- as the module is ready. The worker pool bounds all remote work.
  let pack : Job Unit ← withRegisterJob s!"{m.name}:publish" do
    job.bindM fun _ => do
      -- Like Lake build -o, the map describes only the root package.
      -- Dependency artifacts belong to their own revision and scope.
      unless m.pkg.isRoot do return Job.nil
      let some ref := publish | return Job.nil
      if (← IO.getEnv "LAKE_DIST_CACHE_CHANGED_ONLY") != some "0" then
        unless ← marker.pathExists do return Job.nil
      let hash ← (← m.depHash.fetch).await
      let archive ← m.ltar.fetch
      archive.mapM fun file => do
        let art ← cacheArtifact file "ltar" (useLocalFile := true)
        ref.insert hash art.descr (m.platformIndependent.getD false)

  return (job.toOpaque, (audit.mix pack).toOpaque)

-- Use Lake's resolver for the defaults, package-qualified names, libraries
-- and module targets. Reject unsupported facets before dispatching any job.
private def targets (ws : Workspace) (args : List String) : IO (Array ProjectModule) := do
  let specs ← (parseTargetSpecs ws args).toIO fun err => IO.userError (toString err)
  let mut roots := #[]
  for spec in specs do
    match spec.info.key with
    | .facet (.packageTarget pkg name) facet =>
      let some package := ws.findPackageByKey? pkg | throw <| IO.userError "unknown package"
      let some lib := package.findLeanLib? name | throw <| IO.userError s!"unsupported target {name}"
      unless (facet == LeanLib.defaultFacet && lib.defaultFacets == #[LeanLib.leanArtsFacet]) ||
          facet == LeanLib.leanArtsFacet do throw <| IO.userError s!"unsupported library facet {facet}"
      roots := roots ++ (← lib.getModuleArray)
    | .facet (.packageModule pkg name) facet =>
      let some package := ws.findPackageByKey? pkg | throw <| IO.userError "unknown package"
      let some m := package.findTargetModule? name | throw <| IO.userError s!"unknown module {name}"
      unless facet == Cuenca.outputFacet do throw <| IO.userError s!"unsupported module facet {facet}"
      roots := roots.push m
    | key => throw <| IO.userError s!"unsupported build target {repr key}"
  if roots.isEmpty then throw <| IO.userError "no buildable modules"
  return roots

/-- Schedule on module completion. The second job covers publication and
must finish before the build returns, but does not block importers. -/
abbrev Submit := ProjectModule → Array ProjectModule → FetchM (OpaqueJob × OpaqueJob)

def runFrontend (args : List String)
    (schedule : Array ProjectModule → Submit → FetchM (Job Unit)) : IO Unit := do
  let packages :: mapFile :: "--" :: rest := args | throw <| IO.userError "expected package file and output map"
  let (_, some lean, some lake) ← findInstall? | throw <| IO.userError "missing Lean or Lake installation"
  let tools := lean.sysroot / "libexec" / "cuenca-lake"
  let lean := {lean with lean := tools / "lean", leanir := tools / "leanir", leantar := tools / "leantar"}
  let .ok lakeEnv ← (Lake.Env.compute lake lean none).toBaseIO | throw <| IO.userError "environment"
  let output := if mapFile.isEmpty then none else some (FilePath.mk mapFile)
  let lakeEnv := if output.isSome then {lakeEnv with enableArtifactCache? := none} else lakeEnv
  let packageOverrides ← if packages.isEmpty then pure #[] else Manifest.loadEntries packages
  let some ws ← (loadWorkspace {lakeEnv, packageOverrides, wsDir := ← IO.currentDir, updateToolchain := false}).toBaseIO | throw <| IO.userError "workspace"
  let wfail := rest.contains "--wfail"
  let roots ← targets ws (rest.filter (· != "--wfail"))
  let some tmp ← IO.getEnv "TMPDIR" | throw <| IO.userError "missing scratch directory"
  let ref ← CacheRef.mk
  let publish := output.map fun _ => ref
  let submit : Submit := fun m deps => do
    describe m deps
    dispatch m publish tmp
  try
    ws.runBuild (do
      -- Register discovery failures so Lake reports the actual module and reason.
      let job ← registerJob "Cuenca schedule" (← Job.async (schedule roots submit) (prio := .dedicated))
      job.bindM (sync := true) fun j => pure j) {out := .stdout, failLv := if wfail then .warning else .error}
  finally
    if let some path := output then
      let some _ ← ((← ref.get).writeFile path ws.root.isPlatformIndependent).toBaseIO
        | throw <| IO.userError "output map"

end Cuenca
