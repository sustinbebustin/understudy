package events

import (
	"context"
	"slices"
	"time"

	"github.com/sustinbebustin/understudy/internal/api/eventbridgeapi"
	"github.com/sustinbebustin/understudy/internal/awserr"
	"github.com/sustinbebustin/understudy/internal/ids"
	"github.com/sustinbebustin/understudy/internal/kernel"
	"github.com/sustinbebustin/understudy/internal/registry"
	"github.com/sustinbebustin/understudy/internal/service/events/envelope"
)

// bindServiceEvents binds PutServiceEventInternal, the way another
// service's own events reach EventBridge.
func (s *Service) bindServiceEvents(b eventbridgeapi.Binder) {
	b.PutServiceEventInternal(s.putServiceEvent, registry.Full{})
}

// putServiceEvent puts one AWS service event, such as a CloudWatch alarm
// state change, on the default bus of the call's scope, "which
// automatically receives events from AWS services"
// (cloudwatch-alarms.md 12.4). Rules match it as they match PutEvents
// events. The service is AWS, so its reserved aws. source is not refused.
// The envelope's time is the admission instant to the second, as AWS's
// examples show it (cloudwatch-alarms.md 6.2). The detail comes in Detail,
// or in SensitiveDetail, which the journal redacts; the event is the same.
func (s *Service) putServiceEvent(ctx context.Context, c *kernel.Call, in *eventbridgeapi.PutServiceEventInternalInput) (*eventbridgeapi.PutServiceEventInternalOutput, *awserr.Error) {
	refused := func(why string) *awserr.Error {
		return eventbridgeapi.ErrInternalException("the " + in.Source + " service event " + in.DetailType + " " + why +
			", so it was not put on the default bus. This is a bug in understudy, please report it")
	}
	var text string
	switch {
	case in.Detail != nil && in.SensitiveDetail == nil:
		text = *in.Detail
	case in.Detail == nil && in.SensitiveDetail != nil:
		text = *in.SensitiveDetail
	default:
		return nil, refused("does not carry exactly one of Detail and SensitiveDetail")
	}
	detail, failure := parseDetail(text)
	if failure != nil {
		return nil, refused("carries a detail that is not a JSON object EventBridge accepts")
	}
	scope := c.Scope()
	ev := envelope.Event{
		ID:         s.ids.UUID(ids.KindEventID).String(),
		DetailType: in.DetailType,
		Source:     in.Source,
		Account:    scope.Account.String(),
		Region:     scope.Region.String(),
		Time:       c.Admitted().Wire().Truncate(time.Second),
		Resources:  slices.Clone(in.Resources),
		Detail:     detail,
	}
	c.Touch(busARN(scope, defaultBus))
	if err := s.publish(ctx, c, scope, defaultBus, []envelope.Event{ev}, false); err != nil {
		return nil, err
	}
	return &eventbridgeapi.PutServiceEventInternalOutput{}, nil
}
