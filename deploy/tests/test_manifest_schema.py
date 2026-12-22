import unittest
from test_deployment import ROOT, load

contracts = load("contracts_schema_test", "host/contracts.py")


class ManifestSchemaTests(unittest.TestCase):
    """The deployment has one source format, the format of the runtime."""

    def test_recipe_is_the_only_source_format(self):
        go = (ROOT.parent / "go/internal/prep/recipe.go").read_text()
        self.assertIn('const RecipeFormat = "%s"\n' % contracts.SOURCE_FORMAT, go)
