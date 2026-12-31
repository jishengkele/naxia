package db

import "testing"

func TestBuiltinTemplateTextTrimsWhitespace(t *testing.T) {
	withSpace := builtinTaskTemplate{
		Name:        "x",
		Description: "\n  description  \n",
		Goal:        "  goal\n",
	}
	trimmed := builtinTaskTemplate{
		Name:        "x",
		Description: "description",
		Goal:        "goal",
	}
	if got, want := builtinTemplateText(withSpace), builtinTemplateText(trimmed); got != want {
		t.Fatalf("builtinTemplateText must trim whitespace like the DB write path: got %q want %q", got, want)
	}
	if textDigest(builtinTemplateText(withSpace)) != textDigest(builtinTemplateText(trimmed)) {
		t.Fatal("digest must be stable after trimming")
	}
}
