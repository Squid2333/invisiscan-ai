package pipeline

import "github.com/Squid2333/invisiscan-ai/go/internal/store"

// bestFaceTemplate 沿用 compute_user 的按模板求均值口径，同分取较小的模板 ID。
func bestFaceTemplate(queries [][]float32, templates []store.RecognitionTemplate) (*store.RecognitionTemplate, float32) {
	if len(queries) == 0 {
		return nil, 0
	}
	var best *store.RecognitionTemplate
	var highest float64
	for i := range templates {
		template := &templates[i]
		var sum float64
		for _, query := range queries {
			for j, value := range query {
				sum += float64(value) * float64(template.Vector[j])
			}
		}
		score := sum / float64(len(queries))
		if best == nil || score > highest || (score == highest && template.ID < best.ID) {
			best, highest = template, score
		}
	}
	return best, float32(highest)
}
