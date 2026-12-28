package main

import (
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"html"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
)

func day(unix int64) string { return time.Unix(unix, 0).Format("2006-01-02") }

func fileName(m Msg, ext string) string {
	return safeName(fmt.Sprintf("%s %s - %s", day(m.Date), m.FromName, m.Subject)) + ext
}

// safeName drops characters Windows refuses in file names, and invisible ones
// that can disguise the extension, and caps the length.
func safeName(name string) string {
	name = strings.Map(func(r rune) rune {
		if strings.ContainsRune(`<>:"/\|?*`, r) || unicode.In(r, unicode.Cc, unicode.Cf) {
			return -1
		}
		return r
	}, name)
	name = strings.TrimRight(strings.TrimSpace(name), " .")
	if name == "" {
		return "attachment"
	}
	stem, _, _ := strings.Cut(name, ".")
	device := strings.ToUpper(strings.TrimSpace(stem))
	switch device {
	case "CON", "PRN", "AUX", "NUL", "CONIN$", "CONOUT$", "COM¹", "COM²", "COM³", "LPT¹", "LPT²", "LPT³":
		name = "_" + name
	default:
		if len(device) == 4 && (strings.HasPrefix(device, "COM") || strings.HasPrefix(device, "LPT")) && device[3] >= '1' && device[3] <= '9' {
			name = "_" + name
		}
	}
	if r := []rune(name); len(r) > 120 {
		ext := filepath.Ext(name)
		if extLen := len([]rune(ext)); extLen <= 20 {
			name = strings.TrimRight(string(r[:120-extLen]), " .") + ext
		} else {
			name = strings.TrimRight(string(r[:120]), " .")
		}
	}
	return name
}

// saveEmail writes m to saveDir as self-contained HTML, images inlined.
func saveEmail(dataDir, saveDir string, m Msg, images bool) (string, error) {
	if err := os.MkdirAll(saveDir, 0o755); err != nil {
		return "", err
	}
	prefix := "lightmail-export-" + rand.Text() + "-"
	urls := make(map[string]int)
	var sources []string
	out := rewrite(m.HTML, func(u string) string {
		if !images {
			return ""
		}
		i, exists := urls[u]
		if !exists {
			i = len(sources)
			urls[u] = i
			sources = append(sources, u)
		}
		return prefix + strconv.Itoa(i) + "-"
	}, false) // every image ends up inside the file
	if len(sources) != 0 {
		replacements := make([]string, 2*len(sources))
		jobs := make(chan int)
		var workers sync.WaitGroup
		for range min(4, len(sources)) {
			workers.Go(func() {
				for i := range jobs {
					replacements[2*i] = prefix + strconv.Itoa(i) + "-"
					b, ct, err := fetchImage(dataDir, sources[i])
					if err == nil {
						replacements[2*i+1] = "data:" + ct + ";base64," + base64.StdEncoding.EncodeToString(b)
					}
				}
			})
		}
		for i := range sources {
			jobs <- i
		}
		close(jobs)
		workers.Wait()
		out = strings.NewReplacer(replacements...).Replace(out)
	}
	out = strings.Replace(out, "<head>", "<head><meta charset=\"utf-8\"><title>"+html.EscapeString(m.Subject)+"</title>", 1)
	base := strings.TrimSuffix(fileName(m, ".html"), ".html")
	for n := 1; ; n++ {
		name := base
		if n > 1 {
			name += " (" + strconv.Itoa(n) + ")"
		}
		path := filepath.Join(saveDir, name+".html")
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if errors.Is(err, os.ErrExist) {
			continue
		}
		if err != nil {
			return "", err
		}
		if _, err = f.WriteString(out); err != nil {
			f.Close()
			os.Remove(path)
			return "", err
		}
		if err := f.Close(); err != nil {
			os.Remove(path)
			return "", err
		}
		return path, nil
	}
}
