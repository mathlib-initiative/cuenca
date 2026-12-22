import Lake
import Lake.Load.Resolve
import Lake.Load.Workspace
import Lake.Util.MainM

open Lake

def prepare (args : List String) : MainM Unit := do
  let lean ← LeanInstall.get (← Lean.findSysroot) true
  let .ok env ← (Env.compute (LakeInstall.ofLean lean) lean none true).toBaseIO
    | error "cannot initialize Lake"
  let root ← loadWorkspaceRoot {lakeEnv := env, wsDir := ← IO.currentDir, reconfigure := true}
  unless root.root.relManifestFile == defaultManifestFile &&
      root.root.relPkgsDir == defaultPackagesDir do
    error "the root must use lake-manifest.json and .lake/packages"
  let some lock ← Manifest.load? root.manifestFile
    | error "missing locked manifest"
  unless root.root.fixedToolchain == lock.fixedToolchain do
    error "manifest fixedToolchain differs from lakefile"
  let ws ← root.materializeDeps lock {} true
  for pkg in ws.packages do
    unless pkg.config.buildDir.normalize == defaultBuildDir do
      error s!"package {pkg.baseName} must use .lake/build"
  if args == ["post_update"] then
    MainM.runLoggerIO <| ws.runLakeT do
      for pkg in ws.packages do
        for hook in pkg.postUpdateHooks do
          hook.get.fn pkg

def main (args : List String) : IO UInt32 := do (prepare args).run
