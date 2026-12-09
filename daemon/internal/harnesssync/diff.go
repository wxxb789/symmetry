package harnesssync

import (
	"fmt"
	"strings"
)

type diffLine struct {
	kind byte
	text string
}

func unifiedDiff(name string, before, after []byte) string {
	operations := diffLines(splitDiffLines(before), splitDiffLines(after))
	var changes []int
	for index, operation := range operations {
		if operation.kind != ' ' {
			changes = append(changes, index)
		}
	}
	if len(changes) == 0 {
		return ""
	}
	var builder strings.Builder
	fmt.Fprintf(&builder, "--- a/%s\n+++ b/%s\n", name, name)
	for start := 0; start < len(changes); {
		end := start
		for end+1 < len(changes) && changes[end+1]-changes[end] <= 2*diffContext {
			end++
		}
		hunkStart := max(0, changes[start]-diffContext)
		hunkEnd := min(len(operations), changes[end]+1+diffContext)
		oldStart, newStart := 1, 1
		for _, operation := range operations[:hunkStart] {
			if operation.kind != '+' {
				oldStart++
			}
			if operation.kind != '-' {
				newStart++
			}
		}
		oldCount, newCount := 0, 0
		for _, operation := range operations[hunkStart:hunkEnd] {
			if operation.kind != '+' {
				oldCount++
			}
			if operation.kind != '-' {
				newCount++
			}
		}
		if oldCount == 0 {
			oldStart--
		}
		if newCount == 0 {
			newStart--
		}
		fmt.Fprintf(&builder, "@@ -%d,%d +%d,%d @@\n", oldStart, oldCount, newStart, newCount)
		for _, operation := range operations[hunkStart:hunkEnd] {
			builder.WriteByte(operation.kind)
			builder.WriteString(operation.text)
			builder.WriteByte('\n')
		}
		start = end + 1
	}
	return builder.String()
}

func splitDiffLines(content []byte) []string {
	if len(content) == 0 {
		return nil
	}
	lines := strings.Split(string(content), "\n")
	if lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}

func diffLines(before, after []string) []diffLine {
	if int64(len(before))*int64(len(after)) > 4_000_000 {
		operations := make([]diffLine, 0, len(before)+len(after))
		for _, line := range before {
			operations = append(operations, diffLine{kind: '-', text: line})
		}
		for _, line := range after {
			operations = append(operations, diffLine{kind: '+', text: line})
		}
		return operations
	}
	table := make([][]int, len(before)+1)
	for index := range table {
		table[index] = make([]int, len(after)+1)
	}
	for i := len(before) - 1; i >= 0; i-- {
		for j := len(after) - 1; j >= 0; j-- {
			if before[i] == after[j] {
				table[i][j] = table[i+1][j+1] + 1
			} else if table[i+1][j] >= table[i][j+1] {
				table[i][j] = table[i+1][j]
			} else {
				table[i][j] = table[i][j+1]
			}
		}
	}
	operations := make([]diffLine, 0, len(before)+len(after))
	i, j := 0, 0
	for i < len(before) || j < len(after) {
		switch {
		case i < len(before) && j < len(after) && before[i] == after[j]:
			operations = append(operations, diffLine{kind: ' ', text: before[i]})
			i++
			j++
		case j < len(after) && (i == len(before) || table[i][j+1] >= table[i+1][j]):
			operations = append(operations, diffLine{kind: '+', text: after[j]})
			j++
		default:
			operations = append(operations, diffLine{kind: '-', text: before[i]})
			i++
		}
	}
	return operations
}
