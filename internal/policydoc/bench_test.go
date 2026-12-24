package policydoc_test

import (
	"testing"

	"github.com/sustinbebustin/understudy/internal/policycatalogue"
	"github.com/sustinbebustin/understudy/internal/policydoc"
)

// BenchmarkParse is one policy document parsed: a one-statement grant and
// AWS managed policies as roles attach them.
func BenchmarkParse(b *testing.B) {
	managed := []string{"AdministratorAccess", "PowerUserAccess", "ReadOnlyAccess"}
	type document struct{ name, text string }
	docs := make([]document, 0, 1+len(managed))
	docs = append(docs, document{"one-statement", `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Action":"sqs:*","Resource":"arn:aws:sqs:*:*:work*"}]}`})
	catalogue, err := policycatalogue.Embedded()
	if err != nil {
		b.Fatal(err)
	}
	for _, name := range managed {
		p, ok := catalogue.Lookup("arn:aws:iam::aws:policy/" + name)
		if !ok {
			b.Fatalf("the catalogue has no %s", name)
		}
		docs = append(docs, document{name, p.Document})
	}
	for _, d := range docs {
		b.Run(d.name, func(b *testing.B) {
			text := []byte(d.text)
			b.SetBytes(int64(len(text)))
			b.ReportAllocs()
			for b.Loop() {
				if _, err := policydoc.Parse(text); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
