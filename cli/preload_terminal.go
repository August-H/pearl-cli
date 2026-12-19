package cli

import "fmt"

// validatePreloadInput rejects control bytes that would execute a preloaded
// command immediately (newline/return) or otherwise corrupt the TTY queue.
func validatePreloadInput(value string) error {
	for index := 0; index < len(value); index++ {
		character := value[index]
		if character < 0x20 || character == 0x7f {
			return fmt.Errorf("refusing to preload control characters into the terminal")
		}
	}
	return nil
}
