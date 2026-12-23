// Package lines compares texts line by line.
package lines

import (
	"fmt"
	"strings"
)

// Block is a run of entries that differ: Old[0]:Old[1] of the first list became New[0]:New[1]
// of the second.
type Block struct{ Old, New [2]int }

// biggestTable limits the memory for comparing two long texts. Beyond it, everything between
// the first and the last difference counts as one block.
const biggestTable = 4_000_000

// Blocks compares two lists entry by entry, using their longest common subsequence.
func Blocks(before, after []string) []Block {
	start := 0
	for start < len(before) && start < len(after) && before[start] == after[start] {
		start++
	}
	if start == len(before) && start == len(after) {
		return nil
	}
	oldEnd, newEnd := len(before), len(after)
	for oldEnd > start && newEnd > start && before[oldEnd-1] == after[newEnd-1] {
		oldEnd--
		newEnd--
	}
	rows, cols := oldEnd-start, newEnd-start
	if rows*cols > biggestTable {
		return []Block{{[2]int{start, oldEnd}, [2]int{start, newEnd}}}
	}

	// common[r][c] is the length of the longest common subsequence of before[start+r:oldEnd] and
	// after[start+c:newEnd].
	common := make([][]int32, rows+1)
	cells := make([]int32, (rows+1)*(cols+1))
	for r := range common {
		common[r] = cells[r*(cols+1) : (r+1)*(cols+1)]
	}
	for r := rows - 1; r >= 0; r-- {
		for c := cols - 1; c >= 0; c-- {
			if before[start+r] == after[start+c] {
				common[r][c] = common[r+1][c+1] + 1
			} else {
				common[r][c] = max(common[r+1][c], common[r][c+1])
			}
		}
	}

	var blocks []Block
	for r, c := 0, 0; r < rows || c < cols; {
		if r < rows && c < cols && before[start+r] == after[start+c] {
			r++
			c++
			continue
		}
		b := Block{Old: [2]int{start + r, 0}, New: [2]int{start + c, 0}}
		for r < rows || c < cols {
			if r < rows && c < cols && before[start+r] == after[start+c] {
				break
			}
			if c == cols || r < rows && common[r+1][c] >= common[r][c+1] {
				r++
			} else {
				c++
			}
		}
		b.Old[1], b.New[1] = start+r, start+c
		blocks = append(blocks, b)
	}
	return blocks
}

// Split cuts a text into lines that still have their line ends, so that joining them gives
// back exactly the same text.
func Split(text string) []string {
	lines := strings.SplitAfter(text, "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}

// Changed counts the lines that were added or removed.
func Changed(before, after string) int {
	n := 0
	for _, b := range Blocks(Split(before), Split(after)) {
		n += b.Old[1] - b.Old[0] + b.New[1] - b.New[0]
	}
	return n
}

// Unified writes the difference the way "diff -u" does. An empty text means that the file
// does not exist on that side.
func Unified(name, before, after string, context int) string {
	was, is := Split(before), Split(after)
	blocks := Blocks(was, is)
	if len(blocks) == 0 {
		return ""
	}
	var out strings.Builder
	oldName, newName := name, name
	if before == "" {
		oldName = "/dev/null"
	}
	if after == "" {
		newName = "/dev/null"
	}
	fmt.Fprintf(&out, "--- %s\n+++ %s\n", oldName, newName)

	for first := 0; first < len(blocks); {
		last := first // blocks whose context would overlap go into one hunk
		for last+1 < len(blocks) && blocks[last+1].Old[0]-blocks[last].Old[1] <= 2*context {
			last++
		}
		oldFrom, newFrom := max(0, blocks[first].Old[0]-context), max(0, blocks[first].New[0]-context)
		oldTo, newTo := min(len(was), blocks[last].Old[1]+context), min(len(is), blocks[last].New[1]+context)
		fmt.Fprintf(&out, "@@ -%s +%s @@\n", span(oldFrom, oldTo), span(newFrom, newTo))
		at := oldFrom
		for _, b := range blocks[first : last+1] {
			write(&out, " ", was[at:b.Old[0]])
			write(&out, "-", was[b.Old[0]:b.Old[1]])
			write(&out, "+", is[b.New[0]:b.New[1]])
			at = b.Old[1]
		}
		write(&out, " ", was[at:oldTo])
		first = last + 1
	}
	return out.String()
}

func span(from, to int) string {
	if from == to {
		return fmt.Sprintf("%d,0", from)
	}
	return fmt.Sprintf("%d,%d", from+1, to-from)
}

func write(out *strings.Builder, sign string, lines []string) {
	for _, line := range lines {
		out.WriteString(sign + strings.TrimSuffix(line, "\n") + "\n")
	}
}
