import Lake

namespace Cuenca

abbrev elaboration (m : Lake.Module) := m.elabArts
def cArtifact? (arts : Lake.ModuleOutputArtifacts) := arts.c?

-- importAllArts on released Lake versions can omit private artifacts.
abbrev imports (m : Lake.Module) := m.metaExportInfo
abbrev output (m : Lake.Module) := m.irArts
abbrev outputFacet := Lake.Module.irArtsFacet
end Cuenca
