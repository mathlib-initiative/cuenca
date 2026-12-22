import Lake.Load.Manifest

open Lean Lake

def components : Name → List String
  | .anonymous => []
  | .str parent value => components parent ++ ["s" ++ value]
  | .num parent value => components parent ++ ["n" ++ toString value]

def main : IO Unit := do
  let stdin ← IO.getStdin
  let stdout ← IO.getStdout
  repeat
    let line ← stdin.getLine
    if line.isEmpty then break
    let result := do
      let json ← Json.parse line
      let name : Name ← fromJson? json
      return Json.mkObj [
        ("input", json), ("valid", toJson true),
        ("directory", toJson (name.toString false)), ("components", toJson (components name))
      ]
    match result with
    | .ok json => stdout.putStrLn json.compress
    | .error _ => stdout.putStrLn <| (Json.mkObj [
        ("input", (Json.parse line).toOption.get!), ("valid", toJson false)
      ]).compress
