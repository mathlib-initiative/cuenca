import Lake

namespace Cuenca

abbrev elaboration (m : Lake.Module) := m.leanArts
def cArtifact? (arts : Lake.ModuleOutputArtifacts) := some arts.c

-- importAllArts on released Lake versions can omit private artifacts.
abbrev imports (m : Lake.Module) := m.exportInfo
abbrev output (m : Lake.Module) := m.leanArts
abbrev outputFacet := Lake.Module.leanArtsFacet
end Cuenca
