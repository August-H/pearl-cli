package daemon

import (
	"bufio"
	"io"
	"strconv"
	"strings"
	"testing"
)

func TestReadProviderLine(t *testing.T) {
	long := strings.Repeat("long", 40)
	reader := bufio.NewReaderSize(strings.NewReader("short\n"+long+"\n"+long), 32)
	for _, want := range []string{"short\n", long + "\n", long} {
		var wantErr error
		if want == long {
			wantErr = io.EOF
		}
		if line, err := readProviderLine(reader); string(line) != want || err != wantErr {
			t.Fatalf("got %q, %v; want %q, %v", line, err, want, wantErr)
		}
	}
}

func BenchmarkReadProviderLine(b *testing.B) {
	for _, size := range []int{1024, 1 << 20} {
		b.Run(strconv.Itoa(size), func(b *testing.B) {
			line := strings.Repeat("x", size-1) + "\n"
			source := strings.NewReader(line)
			reader := bufio.NewReaderSize(source, 64<<10)
			b.ReportAllocs()
			for b.Loop() {
				source.Reset(line)
				reader.Reset(source)
				if data, err := readProviderLine(reader); err != nil || len(data) != size {
					b.Fatalf("read %d bytes: %v", len(data), err)
				}
			}
		})
	}
}
