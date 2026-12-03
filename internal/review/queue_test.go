package review

import "testing"

func TestParseDiff(t *testing.T) {
	idx := ParseDiff(`diff --git a/a.go b/a.go
--- a/a.go
+++ b/a.go
@@ -10,4 +10,5 @@ func x() {
 ctx
-old
+new
++++ looks like a header but is an added line
 ctx2
diff --git a/gone.go b/gone.go
--- a/gone.go
+++ /dev/null
@@ -1 +0,0 @@
-bye
`)
	for _, l := range []int{10, 11, 12, 13} {
		if !idx.Commentable("a.go", l) {
			t.Errorf("a.go:%d should be commentable", l)
		}
	}
	if idx.Commentable("a.go", 14) || idx.Commentable("a.go", 0) || idx.Commentable("gone.go", 1) {
		t.Error("line outside the diff marked commentable")
	}
	if fs := idx.Files(); len(fs) != 1 || fs[0] != "a.go" {
		t.Errorf("files: %v", fs)
	}
}
