package platform

import "testing"

func TestParseTesseractTSV(t *testing.T) {
	tsv := "level\tpage_num\tblock_num\tpar_num\tline_num\tword_num\tleft\ttop\twidth\theight\tconf\ttext\n" +
		"1\t1\t0\t0\t0\t0\t0\t0\t800\t600\t-1\t\n" +
		"5\t1\t1\t1\t1\t1\t10\t20\t40\t12\t95\tSave\n" +
		"5\t1\t1\t1\t1\t2\t55\t20\t30\t12\t92\tAs\n" +
		"5\t1\t1\t1\t2\t1\t10\t50\t60\t14\t88\tCancel\n"

	res := parseTesseractTSV(tsv, 100, 200, 2.0, 2.0)
	if res.Engine != "tesseract" {
		t.Fatalf("Engine = %q, want tesseract", res.Engine)
	}
	if res.Text != "Save As\nCancel" {
		t.Fatalf("Text = %q, want %q", res.Text, "Save As\nCancel")
	}
	if len(res.Words) != 3 {
		t.Fatalf("len(Words) = %d, want 3", len(res.Words))
	}
	w0 := res.Words[0]
	if w0.Text != "Save" || w0.X != 120 || w0.Y != 240 || w0.Width != 80 || w0.Height != 24 || w0.CenterX != 160 || w0.CenterY != 252 {
		t.Fatalf("unexpected word[0]: %+v", w0)
	}
}
