package sns

import (
	"context"
	"maps"
	"slices"
	"strconv"

	"github.com/sustinbebustin/understudy/internal/api/snsapi"
	"github.com/sustinbebustin/understudy/internal/authz"
	"github.com/sustinbebustin/understudy/internal/aws"
	"github.com/sustinbebustin/understudy/internal/awserr"
	"github.com/sustinbebustin/understudy/internal/clock"
	"github.com/sustinbebustin/understudy/internal/evidence"
	"github.com/sustinbebustin/understudy/internal/fidelity"
	"github.com/sustinbebustin/understudy/internal/kernel"
	"github.com/sustinbebustin/understudy/internal/registry"
	"github.com/sustinbebustin/understudy/internal/store"
)

// bindTopics binds the topic control plane. SetTopicAttributes's note is
// sns-http-delivery.md 8.1's text. Of the http defaults in DeliveryPolicy,
// defaultHealthyRetryPolicy, defaultThrottlePolicy and defaultRequestPolicy
// apply; disableSubscriptionOverrides and defaultSicklyRetryPolicy are
// stored and echoed, never applied, since what AWS does with them is
// UNVERIFIED (6.2, SNSH-18, SNSH-19).
func (s *Service) bindTopics(b snsapi.Binder) {
	b.CreateTopic(s.createTopic, registry.Full{},
		kernel.WithResources(func(c *kernel.Call, in *snsapi.CreateTopicInput) []aws.ARN {
			return []aws.ARN{topicRef{scope: c.Scope(), name: in.Name}.arn()}
		}),
		// iam:PassRole applies to each delivery-status role the attributes
		// pass; sns:TagResource only to a topic created with tags;
		// sns:PutDataProtectionPolicy never, since a DataProtectionPolicy is
		// refused (iam-enforcement-surfaces.md 10.2, 10.4).
		passing(func(in *snsapi.CreateTopicInput) []aws.ARN { return feedbackRoles(in.Attributes) }),
		kernel.WithActions(func(_ *kernel.Call, in *snsapi.CreateTopicInput) []registry.IAMAction {
			if len(in.Tags) == 0 {
				return nil
			}
			return []registry.IAMAction{{Prefix: "sns", Name: "TagResource"}}
		}))
	b.DeleteTopic(s.deleteTopic, registry.Full{},
		kernel.WithResourceARN(func(in *snsapi.DeleteTopicInput) string { return in.TopicArn }))
	b.GetTopicAttributes(s.getTopicAttributes, registry.Full{},
		kernel.WithResourceARN(func(in *snsapi.GetTopicAttributesInput) string { return in.TopicArn }))
	b.SetTopicAttributes(s.setTopicAttributes, registry.Partial{Note: "Policy is stored and echoed, evaluated under iam.enforce=advise, which journals each denial, and enforced under iam.enforce=enforce; " +
		"KmsMasterKeyId, TracingConfig, ArchivePolicy and the delivery-status attributes are stored and echoed, never applied; " +
		"the http defaults in DeliveryPolicy apply to http and https subscriptions; " + notePassRole},
		kernel.WithResourceARN(func(in *snsapi.SetTopicAttributesInput) string { return in.TopicArn }),
		// iam:PassRole applies to the delivery-status role the attribute
		// passes (iam-enforcement-surfaces.md 10.2, 10.4).
		passing(func(in *snsapi.SetTopicAttributesInput) []aws.ARN {
			if in.AttributeValue == nil {
				return nil
			}
			return feedbackRoles(map[string]string{in.AttributeName: *in.AttributeValue})
		}))
	b.ListTopics(s.listTopics, registry.Full{})
}

// passing declares the IAM roles a call passes to SNS, which roles reads
// from the valid input: step 8 asks the caller's iam:PassRole on each role
// with iam:PassedToService sns.amazonaws.com, the value the Service
// Authorization Reference fixes for CreateTopic, SetTopicAttributes,
// Subscribe and SetSubscriptionAttributes, and the access record keeps the
// same (iam-enforcement-surfaces.md 10.2). A call that passes no role asks
// and records none (10.4). What AWS answers a caller who may not pass the
// role is unrecorded: passRoleDenied states what understudy answers.
func passing[In any](roles func(*In) []aws.ARN) kernel.BindOption {
	return kernel.WithPassedRoles("sns.amazonaws.com", func(_ *kernel.Call, in *In) []aws.ARN { return roles(in) })
}

// notePassRole is what the coverage of a role-passing call says of the
// caller's iam:PassRole (passRoleDenied). CreateTopic, marked Full, carries
// no note: the switch states it.
const notePassRole = "under iam.enforce=enforce the caller needs iam:PassRole on a role the call passes (a delivery-status role, a SubscriptionRoleArn), " +
	"asked with iam:PassedToService sns.amazonaws.com, and a caller without it is refused with AuthorizationError, which is inferred (sns.passrole.denied)"

// passRoleDenied is what the four role-passing calls answer a caller who
// may not pass a role they name: SNS's own denial, AuthorizationError at
// 403 (sns.denial.text), with IAM's text for iam:PassRole on the role,
// before the topic or subscription is looked up, so nothing is stored. AWS
// documents only that the action is required (iam-enforcement-surfaces.md
// 10.2, 10.4); the text follows Lambda's recorded refusal (IAM-ENF-26),
// and the order SNS's recorded one for its own actions (5.3).
func passRoleDenied() fidelity.Entry {
	return authz.EnforcementSwitch("sns.passrole.denied", "AuthorizationError 403 with iam:PassRole as IAM spells it, before the topic is looked up",
		evidence.Inferred, "10.4", "IAM-ENF-45", []string{"sns.CreateTopic", "sns.SetTopicAttributes", "sns.Subscribe", "sns.SetSubscriptionAttributes"})
}

// feedbackRoles are the IAM roles the delivery-status attributes pass, in
// attribute-name order; a value that is not an IAM ARN passes none.
func feedbackRoles(attributes map[string]string) []aws.ARN {
	var out []aws.ARN
	for _, name := range slices.Sorted(maps.Keys(attributes)) {
		for _, p := range feedbackProtocols() {
			if name != p+"SuccessFeedbackRoleArn" && name != p+"FailureFeedbackRoleArn" {
				continue
			}
			if a, err := aws.ParseARN(attributes[name]); err == nil && a.Service == "iam" && !slices.Contains(out, a) {
				out = append(out, a)
			}
		}
	}
	return out
}

// subscriptionRole is the IAM role a SubscriptionRoleArn value passes; a
// value that is not an IAM ARN passes none. The role is passed whatever the
// protocol, as SetSubscriptionAttributes stores it for firehose too
// (iam-enforcement-surfaces.md 10.2, 10.4).
func subscriptionRole(value string) []aws.ARN {
	if a, err := aws.ParseARN(value); err == nil && a.Service == "iam" {
		return []aws.ARN{a}
	}
	return nil
}

// createTopic creates a topic, or returns the existing one's ARN when the
// request's attributes and tags agree with it (sns.md 2.1).
func (s *Service) createTopic(_ context.Context, c *kernel.Call, in *snsapi.CreateTopicInput) (*snsapi.CreateTopicOutput, *awserr.Error) {
	if in.DataProtectionPolicy != nil {
		return nil, errDataProtectionNotImplemented()
	}
	fifo, err := fifoRequested(in.Name, in.Attributes)
	if err != nil {
		return nil, err
	}
	settings, err := createSettings(fifo, c.Scope().Partition, in.Attributes)
	if err != nil {
		return nil, err
	}
	tags, err := tagMap(in.Tags)
	if err != nil {
		return nil, err
	}
	if len(tags) > maxTags {
		return nil, errTagLimit()
	}
	ref := topicRef{scope: c.Scope(), name: in.Name}
	_, err = kernel.Write(c, s.cells, ref.scope, func(st *State, _ clock.Instant, tx *kernel.Tx) (struct{}, *awserr.Error) {
		if existing, ok := st.Topics[ref.name]; ok {
			tx.Unchanged()
			return struct{}{}, recreateConflict(ref, &existing, settings, tags)
		}
		t := Topic{Name: ref.name, Kind: Standard{}}
		if fifo {
			t.Kind = FIFO{}
		}
		for _, set := range settings {
			set.apply(&t)
		}
		if len(tags) > 0 {
			t.Tags = tags
		}
		st.Topics[ref.name] = t
		return struct{}{}, nil
	})
	if err != nil {
		return nil, err
	}
	return &snsapi.CreateTopicOutput{TopicArn: new(ref.arn().String())}, nil
}

// recreateConflict is the answer to a CreateTopic of an existing topic
// (sns.md 2.1): nil when every requested attribute has the value the topic
// shows and every requested tag is on it, else the recorded conflict.
func recreateConflict(ref topicRef, existing *Topic, settings []topicSetting, tags map[string]string) *awserr.Error {
	current := renderTopicAttributes(ref, existing)
	for _, set := range settings {
		if current[set.name] != set.shown {
			return errReason("Attributes", "Topic already exists with different attributes")
		}
	}
	for k, v := range tags {
		if have, ok := existing.Tags[k]; !ok || have != v {
			return errReason("Tags", "Topic already exists with different tags")
		}
	}
	return nil
}

// fifoRequested checks a CreateTopic name against its FifoTopic attribute:
// a FIFO topic is named <name>.fifo and created with FifoTopic=true, and
// any other combination is "Invalid parameter: Topic Name" (sns.md 2.1).
func fifoRequested(name string, attrs map[string]string) (bool, *awserr.Error) {
	fifo := false
	if v, ok := attrs[attrFifoTopic]; ok {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return false, errReason("Attributes", attrFifoTopic)
		}
		fifo = b
	}
	if !validTopicName(name, fifo) {
		return false, errInvalidParameter("Topic Name")
	}
	return fifo, nil
}

// createSettings checks CreateTopic's attributes other than FifoTopic, in
// name order so the first bad one is reported the same way every time.
func createSettings(fifo bool, partition aws.Partition, attrs map[string]string) ([]topicSetting, *awserr.Error) {
	var out []topicSetting
	for _, name := range slices.Sorted(maps.Keys(attrs)) {
		if name == attrFifoTopic {
			continue
		}
		set, detail := topicAttribute(fifo, partition, name, attrs[name])
		if detail != "" {
			return nil, errReason("Attributes", detail)
		}
		out = append(out, set)
	}
	return out, nil
}

// deleteTopic deletes a topic, detaching its subscriptions: they receive
// nothing but stay readable for detachedRetention. Deleting a topic that
// does not exist succeeds (sns.md 2.2).
func (s *Service) deleteTopic(_ context.Context, c *kernel.Call, in *snsapi.DeleteTopicInput) (*snsapi.DeleteTopicOutput, *awserr.Error) {
	ref, err := resolveTopic(c, "TopicArn", in.TopicArn)
	if err != nil {
		return nil, err
	}
	_, err = kernel.Write(c, s.cells, ref.scope, func(st *State, now clock.Instant, tx *kernel.Tx) (struct{}, *awserr.Error) {
		t, ok := st.Topics[ref.name]
		if !ok {
			tx.Unchanged()
			return struct{}{}, nil
		}
		st.detach(&t, now)
		delete(st.Topics, ref.name)
		return struct{}{}, nil
	})
	if err != nil {
		return nil, err
	}
	return &snsapi.DeleteTopicOutput{}, nil
}

// getTopicAttributes returns every attribute of a topic as strings.
func (s *Service) getTopicAttributes(_ context.Context, c *kernel.Call, in *snsapi.GetTopicAttributesInput) (*snsapi.GetTopicAttributesOutput, *awserr.Error) {
	ref, err := resolveTopic(c, "TopicArn", in.TopicArn)
	if err != nil {
		return nil, err
	}
	t, ok := s.readTopic(ref)
	if !ok {
		return nil, errTopicNotFound()
	}
	return &snsapi.GetTopicAttributesOutput{Attributes: renderTopicAttributes(ref, &t)}, nil
}

// setTopicAttributes sets one attribute. FifoTopic is fixed at CreateTopic
// (sns.md 2.1); an absent AttributeValue is the empty string.
func (s *Service) setTopicAttributes(_ context.Context, c *kernel.Call, in *snsapi.SetTopicAttributesInput) (*snsapi.SetTopicAttributesOutput, *awserr.Error) {
	ref, err := resolveTopic(c, "TopicArn", in.TopicArn)
	if err != nil {
		return nil, err
	}
	if in.AttributeName == attrFifoTopic {
		return nil, errInvalidParameter("AttributeName")
	}
	value := ""
	if in.AttributeValue != nil {
		value = *in.AttributeValue
	}
	set, detail := topicAttribute(ref.fifo(), ref.scope.Partition, in.AttributeName, value)
	if detail != "" {
		return nil, errInvalidParameter(detail)
	}
	_, err = writeTopic(s, c, ref, func(t *Topic, _ clock.Instant, _ *kernel.Tx) (struct{}, *awserr.Error) {
		if detail := set.refusal(t); detail != "" {
			return struct{}{}, errInvalidParameter(detail)
		}
		set.apply(t)
		if reason := t.largeMessageViolation(); reason != "" {
			return struct{}{}, errLargeMessages(reason)
		}
		return struct{}{}, nil
	})
	if err != nil {
		return nil, err
	}
	return &snsapi.SetTopicAttributesOutput{}, nil
}

// listTopics lists the caller's topics in its region by name, 100 a page.
func (s *Service) listTopics(_ context.Context, c *kernel.Call, in *snsapi.ListTopicsInput) (*snsapi.ListTopicsOutput, *awserr.Error) {
	scope := c.Scope()
	names := store.View(s.cells, scope, func(st *State) []string { return slices.Sorted(maps.Keys(st.Topics)) })
	p, err := page(listingTopics, names, func(name string) string { return name }, in.NextToken)
	if err != nil {
		return nil, err
	}
	out := &snsapi.ListTopicsOutput{Topics: make([]snsapi.Topic, 0, len(p.Items)), NextToken: p.Next}
	for _, name := range p.Items {
		out.Topics = append(out.Topics, snsapi.Topic{TopicArn: new(topicRef{scope: scope, name: name}.arn().String())})
	}
	return out, nil
}

// writeTopic runs fn on a copy of the topic ref names, without its expired
// subscriptions, and stores the copy when fn succeeds; a topic that does
// not exist is NotFound.
func writeTopic[R any](s *Service, c *kernel.Call, ref topicRef, fn func(t *Topic, now clock.Instant, tx *kernel.Tx) (R, *awserr.Error)) (R, *awserr.Error) {
	return kernel.Write(c, s.cells, ref.scope, func(st *State, now clock.Instant, tx *kernel.Tx) (R, *awserr.Error) {
		t, ok := st.writable(ref.name, now)
		if !ok {
			var zero R
			return zero, errTopicNotFound()
		}
		r, err := fn(&t, now, tx)
		if err != nil {
			return r, err
		}
		st.Topics[ref.name] = t
		return r, nil
	})
}
