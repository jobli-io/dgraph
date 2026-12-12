// fieldlengths reads an RDF export (gzipped, on stdin) and reports, for each predicate named in
// the file given as its argument, how long its string values are in characters: the count, the
// 50th, 90th, 99th and 99.9th percentile and the longest. Reads only. For choosing field limits
// from real data without querying a serving database.
//
//	gsutil cat gs://.../g01.rdf.gz | go run ./fieldlengths preds.txt > lengths.json
package main

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strconv"
	"unicode/utf8"
)

type stat struct {
	Values int `json:"values"`
	P50    int `json:"p50"`
	P90    int `json:"p90"`
	P99    int `json:"p99"`
	P999   int `json:"p999"`
	Max    int `json:"max"`
	// Over gives, for each of a set of lengths, how many values are longer than it.
	Over map[int]int `json:"over"`
}

var thresholds = []int{20, 32, 40, 50, 64, 80, 100, 120, 150, 200, 254, 300, 500, 1000, 2000, 2048, 5000,
	10000, 15000, 20000, 25000, 50000, 65535, 100000, 200000, 500000, 1000000}

func main() {
	want := map[string]bool{}
	f, err := os.ReadFile(os.Args[1])
	if err != nil {
		panic(err)
	}
	for _, l := range bytes.Split(f, []byte("\n")) {
		if len(l) > 0 {
			want[string(l)] = true
		}
	}
	gz, err := gzip.NewReader(bufio.NewReaderSize(os.Stdin, 1<<22))
	if err != nil {
		panic(err)
	}
	r := bufio.NewReaderSize(gz, 1<<22)
	hist := map[string]map[int]int{}
	lines := 0
	for {
		line, err := r.ReadSlice('\n')
		if err == bufio.ErrBufferFull {
			// a line longer than the buffer: gather it whole
			full := append([]byte(nil), line...)
			for err == bufio.ErrBufferFull {
				line, err = r.ReadSlice('\n')
				full = append(full, line...)
			}
			line = full
		}
		if len(line) > 0 {
			lines++
			measure(line, want, hist)
		}
		if err != nil {
			break
		}
	}
	out := map[string]stat{}
	for p, h := range hist {
		lens := make([]int, 0, len(h))
		n := 0
		for l, c := range h {
			lens = append(lens, l)
			n += c
		}
		sort.Ints(lens)
		at := func(q float64) int {
			k := int(float64(n) * q)
			seen := 0
			for _, l := range lens {
				seen += h[l]
				if seen > k {
					return l
				}
			}
			return lens[len(lens)-1]
		}
		over := map[int]int{}
		for _, t := range thresholds {
			for l, c := range h {
				if l > t {
					over[t] += c
				}
			}
		}
		out[p] = stat{Values: n, P50: at(0.5), P90: at(0.9), P99: at(0.99), P999: at(0.999), Max: lens[len(lens)-1], Over: over}
	}
	fmt.Fprintf(os.Stderr, "%d lines, %d predicates measured\n", lines, len(out))
	_ = json.NewEncoder(os.Stdout).Encode(out)
}

// measure reads `<s> <pred> "value"...` and counts the value's length in characters.
func measure(line []byte, want map[string]bool, hist map[string]map[int]int) {
	i := bytes.IndexByte(line, '>')
	if i < 0 || i+2 >= len(line) || line[i+2] != '<' {
		return
	}
	j := bytes.IndexByte(line[i+3:], '>')
	if j < 0 {
		return
	}
	pred := string(line[i+3 : i+3+j])
	if !want[pred] {
		return
	}
	rest := line[i+3+j+1:]
	q := bytes.IndexByte(rest, '"')
	if q < 0 {
		return
	}
	// the closing quote: the last one before the type or language tag
	end := bytes.LastIndexByte(rest, '"')
	if end <= q {
		return
	}
	lit := rest[q : end+1]
	n := 0
	if s, err := strconv.Unquote(string(lit)); err == nil {
		n = utf8.RuneCountInString(s)
	} else {
		n = utf8.RuneCount(lit) - 2
	}
	h := hist[pred]
	if h == nil {
		h = map[int]int{}
		hist[pred] = h
	}
	h[n]++
}
