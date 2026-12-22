package pathmap

import "testing"

// Unsafe head roots must be dropped, not applied. For example, a manifest
// whose cmd is a bare "lean" gives a head toolchain of ".", which would
// rewrite every dot in every path.
func TestNew_DropsDegenerateRoots(t *testing.T) {
	w := WorkerRoots{
		Workspace: "/w", LakeDir: "/w/.lake",
		Toolchain: "/tc/bin", ToolchainRoot: "/tc",
	}
	cases := []struct {
		name string
		tr   *PathTranslator
		in   string
		want string
	}{
		{
			name: "dot head-toolchain is ignored",
			tr:   New("/head", "/head/.lake", ".", "", w),
			in:   "/other/file.v1.olean",
			want: "/other/file.v1.olean",
		},
		{
			name: "slash head-root is ignored",
			tr:   New("/", "", "", "", w),
			in:   "/anything/at/all",
			want: "/anything/at/all",
		},
		{
			name: "relative head-root is ignored",
			tr:   New("rel/path", "", "", "", w),
			in:   "rel/path/x",
			want: "rel/path/x",
		},
		{
			name: "empty worker side never deletes the prefix",
			tr:   New("/head", "", "", "", WorkerRoots{}),
			in:   "/head/src/Foo.lean",
			want: "/head/src/Foo.lean",
		},
		{
			name: "valid pairs still translate",
			tr:   New("/head", "/head/.lake", "", "", w),
			in:   "/head/.lake/build/Foo.olean",
			want: "/w/.lake/build/Foo.olean",
		},
	}
	for _, c := range cases {
		if got := c.tr.TranslateString(c.in); got != c.want {
			t.Errorf("%s: TranslateString(%q) = %q, want %q", c.name, c.in, got, c.want)
		}
	}
}
