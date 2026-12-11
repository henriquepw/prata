package table

import (
	"net/url"
	"slices"
	"strings"
)

// Sort is a table's order in the page's query: Param holds a column key, with "-" before it for descending.
type Sort struct {
	Query   url.Values
	Param   string
	Default string
}

// NewSort reads the order of query's "sort", falling back to def.
func NewSort(query url.Values, def string) Sort {
	return Sort{Query: query, Param: "sort", Default: def}
}

// Key is the column the table sorts by and whether it is descending.
func (s Sort) Key() (string, bool) {
	value := s.Query.Get(s.Param)
	if value == "" {
		value = s.Default
	}

	key, desc := strings.CutPrefix(value, "-")

	return key, desc
}

// Href is the page's query sorting by key: ascending, or descending when key is already ascending.
func (s Sort) Href(key string) string {
	query := url.Values{}
	for k, v := range s.Query {
		query[k] = v
	}

	current, desc := s.Key()
	query.Set(s.Param, key)
	if current == key && !desc {
		query.Set(s.Param, "-"+key)
	}

	return "?" + query.Encode()
}

// aria is the column's aria-sort.
func (s Sort) aria(key string) string {
	current, desc := s.Key()
	switch {
	case current != key:
		return "none"
	case desc:
		return "descending"
	default:
		return "ascending"
	}
}

// CompareText orders a and b ignoring case.
func CompareText(a, b string) int {
	return strings.Compare(strings.ToLower(a), strings.ToLower(b))
}

// Apply sorts rows by the column in by named by s, keeping the order of ties; an unknown column falls back to the default.
func Apply[T any](s Sort, rows []T, by map[string]func(a, b T) int) {
	key, desc := s.Key()
	cmp, ok := by[key]
	if !ok {
		key, desc = strings.CutPrefix(s.Default, "-")
		cmp = by[key]
	}

	if cmp == nil {
		return
	}

	slices.SortStableFunc(rows, func(a, b T) int {
		if desc {
			return cmp(b, a)
		}

		return cmp(a, b)
	})
}
