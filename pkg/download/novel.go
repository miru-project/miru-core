package download

import (
	"fmt"
	"os"
	"strings"
)

// Novel (fikushon) download: a list of text/HTML page URLs fetched by the
// shared page machinery in manga.go and concatenated into ONE .txt here.
// Like manga, the task hands off in Converting with the artifact on disk —
// the frontend's move pass lands it in the user's download tree.

// packageNovelText joins the downloaded novel pages into one plain-text file
// in list order, with a blank line between pages so the boundaries stay
// visible. Returns the final artifact path.
func packageNovelText(param *PageTaskParam) (string, error) {
	out := artifactPath(&Progress{TaskID: param.taskID, MediaType: Novel}, param, ".txt")
	var sb strings.Builder
	for i := range param.urls {
		data, err := os.ReadFile(pagePath(param, i))
		if err != nil {
			return "", fmt.Errorf("read page %d: %w", i, err)
		}
		if i > 0 {
			sb.WriteString("\n\n")
		}
		sb.Write(data)
	}
	if err := os.WriteFile(out, []byte(sb.String()), 0o644); err != nil {
		return "", err
	}
	return out, nil
}