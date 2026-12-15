package log

import "testing"

func BenchmarkLogDebugAtInfoLevel(b *testing.B) {
	prevLevel := GetLevel()
	b.Cleanup(func() {
		_ = SetConsoleLevel("")
		SetConsoleEnabled(true)
		_ = SetLevel(prevLevel.String())
	})
	_ = SetConsoleLevel("")
	SetConsoleEnabled(true)
	if err := SetLevel("info"); err != nil {
		b.Fatal(err)
	}

	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		Debug("record not found", "source", "gorm", "duration", "120µs", "rows", 0, "sql", "SELECT 1")
	}
}
