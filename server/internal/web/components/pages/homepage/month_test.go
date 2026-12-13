package homepage

import (
	"fmt"
	"testing"
)

func TestDailyWeeks(t *testing.T) {
	// December 2026 starts on a Tuesday: weeks of 5, 7, 7, 7 and 5 days.
	d := daily{Lead: 2}
	for day := 1; day <= 31; day++ {
		d.Cells = append(d.Cells, dailyCell{Date: fmt.Sprintf("2026-12-%02d", day), Day: day, Spent: 1, Limit: 10})
	}

	weeks := d.weeks("2026-12-11")

	got := []int{}
	for _, w := range weeks {
		got = append(got, len(w.Cells))
	}

	if fmt.Sprint(got) != "[5 7 7 7 5]" {
		t.Fatalf("week sizes = %v", got)
	}

	if !weeks[1].Current || weeks[0].Current || weeks[1].Spent != 7 || weeks[1].Limit != 70 {
		t.Fatalf("second week = %+v", weeks[1])
	}
}

func TestDailySpent(t *testing.T) {
	d := daily{Budget: 100, Cells: []dailyCell{{Spent: 30}, {Spent: 90}}}
	if got := d.spent(); got != 120 {
		t.Fatalf("spent = %d, want 120", got)
	}
}
