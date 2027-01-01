package ses

import (
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/sustinbebustin/understudy/internal/api/sesapi"
	"github.com/sustinbebustin/understudy/internal/api/sesv2api"
	"github.com/sustinbebustin/understudy/internal/awserr"
	"github.com/sustinbebustin/understudy/internal/clock"
	"github.com/sustinbebustin/understudy/internal/paging"
)

// listing is one paged SES list operation, written "<API>.<Operation>" as
// its tokens name it. Its NextToken is understudy's own and opaque (AWS's
// is opaque base64 of about 600 characters, SES-14, ses.md 5.3): it names
// the operation and the key of the next page's first item, so items created
// or deleted between pages never make a listing repeat an item or skip one
// present throughout (inferred, see internal/paging; what AWS does then is
// UNVERIFIED, SES-35).
type listing paging.Listing

// The SES listings. v1's and v2's listing of the same resources are two:
// each reads only the tokens its own pages issued.
const (
	listingIdentities          listing = "ses.ListIdentities"
	listingTemplates           listing = "ses.ListTemplates"
	listingConfigurationSets   listing = "ses.ListConfigurationSets"
	listingEmailIdentities     listing = "sesv2.ListEmailIdentities"
	listingEmailTemplates      listing = "sesv2.ListEmailTemplates"
	listingConfigurationSetsV2 listing = "sesv2.ListConfigurationSets"
)

// refuse is the answer to a NextToken no page of l issued, whether it is
// text that is no token or another listing's token: InvalidParameterValue
// on v1 and BadRequestException on v2, naming the token and the operation.
// The text is understudy's; AWS's answer is UNVERIFIED (SES-35).
func (l listing) refuse(token string) *awserr.Error {
	api, op, _ := strings.Cut(string(l), ".")
	text := "NextToken " + strconv.Quote(token) + " was not returned by " + op
	if API(api) == APIv2 {
		return sesv2api.ErrBadRequestException(text)
	}
	return sesapi.ErrInvalidParameterValue(text)
}

// order is the direction a listing's keys run in.
type order uint8

const (
	ascending order = iota
	descending
)

// page sorts items in place by key in dir and returns the part of them a
// call of l answers: at most limit of them, from the one token names (the
// first when token is nil), and the NextToken of the page after when more
// remain. Keys are unique and never empty. An empty page is an empty slice,
// never nil: AWS answers an empty list ([], ses.md 7).
func page[T any](l listing, items []T, key func(T) string, dir order, limit int, token *string) (part []T, next *string, err *awserr.Error) {
	cut := paging.Keyset[T]
	if dir == descending {
		cut = paging.KeysetDescending[T]
	}
	slices.SortFunc(items, func(a, b T) int {
		if dir == descending {
			a, b = b, a
		}
		return strings.Compare(key(a), key(b))
	})
	p, markerErr := cut(paging.Listing(l), items, key, limit, token)
	if markerErr != nil {
		return nil, nil, l.refuse(markerErr.Marker)
	}
	if len(p.Items) == 0 {
		return []T{}, nil, nil
	}
	return p.Items, p.Next, nil
}

// listed is what a listing in creation order reads of a template or a
// configuration set. The order AWS lists them in is UNVERIFIED (SES-35).
type listed struct {
	// Seq is the item's creation sequence, which the listing pages by.
	Seq     uint64
	Name    string
	Created clock.Instant
}

// key is l's paging key: the digits of its Seq, padded so that keys sort
// as the numbers do.
func (l listed) key() string { return fmt.Sprintf("%020d", l.Seq) }
