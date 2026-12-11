package client

import "testing"

func TestChordFilter_Filter(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name       string
		chunks     []string
		want       string
		disconnect bool
	}{
		{name: "chord at session start", chunks: []string{"~."}, want: "", disconnect: true},
		{name: "chord after enter", chunks: []string{"ls\r~."}, want: "ls\r", disconnect: true},
		{name: "chord after newline split across reads", chunks: []string{"ls\n", "~", "."}, want: "ls\n", disconnect: true},
		{name: "mid-line tilde dot is text", chunks: []string{"a~."}, want: "a~."},
		{name: "double tilde sends one", chunks: []string{"~~."}, want: "~."},
		{name: "tilde then other key", chunks: []string{"~x"}, want: "~x"},
		{name: "tilde then enter keeps line start", chunks: []string{"~\r~."}, want: "~\r", disconnect: true},
		{name: "ctrl-c passes through", chunks: []string{"\x03", "\r\x03"}, want: "\x03\r\x03"},
		{name: "bytes after chord discarded", chunks: []string{"\r~.rm -rf"}, want: "\r", disconnect: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			f := newChordFilter()
			var got []byte
			var quit bool
			for _, c := range tt.chunks {
				got, quit = f.Filter(got, []byte(c))
				if quit {
					break
				}
			}
			if string(got) != tt.want || quit != tt.disconnect {
				t.Errorf("got %q disconnect=%v, want %q disconnect=%v", got, quit, tt.want, tt.disconnect)
			}
		})
	}
}
