package gosdk_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatch"
	"github.com/aws/aws-sdk-go-v2/service/cloudwatch/types"
	"github.com/aws/aws-sdk-go-v2/service/sns"
	sqsapi "github.com/aws/aws-sdk-go-v2/service/sqs"
	sqstypes "github.com/aws/aws-sdk-go-v2/service/sqs/types"
)

// An alarm notifies a topic that still has the policy CreateTopic gave it:
// AWS delivered through such a topic and recorded "Successfully executed
// action" (CWA-16, CWA-11; the fixture of cwa 13.1 is a bare create-topic).
// The default policy admits only a call carrying AWS:SourceOwner, the
// owner's account (sns.md 2.2), so under --iam-enforce enforce, where the
// iam-loop runs this, the alarm's publish must carry it (switch
// cloudwatch.alarm.sns.source-owner, inferred; iam-enforcement-surfaces.md
// 7.2). No topic policy is set here: AWS needs none.
func TestCloudWatchAlarmNotifiesThroughATopicWithItsDefaultPolicy(t *testing.T) {
	acct := account(t)
	topicARN := createTopic(t, name(t, "default-policy-topic"), nil)
	attrs, err := sns.NewFromConfig(awsCfg).GetTopicAttributes(t.Context(), &sns.GetTopicAttributesInput{TopicArn: aws.String(topicARN)})
	ok(t, err, "GetTopicAttributes")
	var policy struct {
		Statement []struct {
			Principal map[string]string
			Condition map[string]map[string]string
		}
	}
	if err := json.Unmarshal([]byte(attrs.Attributes["Policy"]), &policy); err != nil || len(policy.Statement) != 1 ||
		policy.Statement[0].Principal["AWS"] != "*" || policy.Statement[0].Condition["StringEquals"]["AWS:SourceOwner"] != acct {
		t.Fatalf("topic Policy = %s (%v), want the default: AWS \"*\" under AWS:SourceOwner %s (sns.md 2.2)", attrs.Attributes["Policy"], err, acct)
	}
	queueURL, _ := subscribeQueue(t, topicARN, name(t, "default-policy-inbox"), nil, map[string]string{"RawMessageDelivery": "true"})

	client := cloudwatch.NewFromConfig(awsCfg)
	alarmName := name(t, "default-policy")
	in := alarmInput(alarmName)
	// cwa 13.1: the recorded alarms ignore missing data, so no evaluation
	// moves the state SetAlarmState sets.
	in.TreatMissingData, in.AlarmActions = aws.String("ignore"), []string{topicARN}
	putAlarm(t, in)
	_, err = client.SetAlarmState(t.Context(), &cloudwatch.SetAlarmStateInput{
		AlarmName: aws.String(alarmName), StateValue: types.StateValueAlarm, StateReason: aws.String("delivered"),
	})
	ok(t, err, "SetAlarmState ALARM")

	msgs := drain(t, queueURL, 10*time.Second)
	if len(msgs) != 1 {
		t.Fatalf("notifications after SetAlarmState ALARM = %q, want one", bodies(msgs))
	}
	var n struct{ AlarmName, NewStateValue string }
	if err := json.Unmarshal([]byte(aws.ToString(msgs[0].Body)), &n); err != nil || n.AlarmName != alarmName || n.NewStateValue != "ALARM" {
		t.Errorf("notification = %s (%v), want %s in ALARM (cwa 5.1)", aws.ToString(msgs[0].Body), err, alarmName)
	}
	// cwa 8.3: the Action item follows the publish.
	eventually(t, 30*time.Second, 500*time.Millisecond, "the alarm's Action history item", func() (bool, string) {
		out, err := client.DescribeAlarmHistory(t.Context(), &cloudwatch.DescribeAlarmHistoryInput{
			AlarmName: aws.String(alarmName), HistoryItemType: types.HistoryItemTypeAction,
		})
		ok(t, err, "DescribeAlarmHistory")
		if len(out.AlarmHistoryItems) == 0 {
			return false, "no Action item yet"
		}
		if got, want := aws.ToString(out.AlarmHistoryItems[0].HistorySummary), "Successfully executed action "+topicARN; len(out.AlarmHistoryItems) != 1 || got != want {
			t.Errorf("Action items = %d, the newest %q; want one %q (CWA-16)", len(out.AlarmHistoryItems), got, want)
		}
		return true, ""
	})
}

// The notification of an alarm defined with Metrics, here an error rate
// over two metrics, carries a Trigger with a numeric Period, the alarm's
// queries as Metrics, and none of the single-metric members: the form of
// AWS's SDK fixture
// (https://github.com/aws/aws-lambda-go/blob/v1.55.1/events/testdata/cloudwatch-alarm-sns-payload-multiple-metrics.json)
// and of the messages kept in aws-samples/kinesis-auto-scaling and
// jojoldu/blog-code (cwa 5.1). A consumer typed as aws-lambda-go's
// CloudWatchAlarmTrigger or the Rust aws_lambda_events one reads Period as
// an integer and walks Metrics. Only what every sample shows is asserted;
// the member order and the points no sample settles are not (CWA-28). The
// topic policy is the documented grant (cwa 5.3).
func TestCloudWatchMetricsAlarmNotificationListsItsQueries(t *testing.T) {
	alarmName := name(t, "error-rate")
	topicARN := createTopic(t, name(t, "math-alarm-topic"), nil)
	allowTopicDelivery(t, topicARN, "cloudwatch.amazonaws.com", "arn:aws:cloudwatch:"+region()+":"+account(t)+":alarm:"+alarmName)
	queueURL, _ := subscribeQueue(t, topicARN, name(t, "math-alarm-inbox"), nil, map[string]string{"RawMessageDelivery": "true"})

	lambdaMetric := func(id, metric string) types.MetricDataQuery {
		return types.MetricDataQuery{Id: aws.String(id), ReturnData: aws.Bool(false), MetricStat: &types.MetricStat{
			Metric: &types.Metric{
				Namespace: aws.String("AWS/Lambda"), MetricName: aws.String(metric),
				Dimensions: []types.Dimension{{Name: aws.String("FunctionName"), Value: aws.String("orders")}},
			},
			Period: aws.Int32(60), Stat: aws.String("Sum"),
		}}
	}
	putAlarm(t, &cloudwatch.PutMetricAlarmInput{
		AlarmName: aws.String(alarmName), AlarmDescription: aws.String("error rate of orders"),
		Metrics: []types.MetricDataQuery{
			{Id: aws.String("e1"), Expression: aws.String("m1/m2*100"), Label: aws.String("ErrorRate"), ReturnData: aws.Bool(true)},
			lambdaMetric("m1", "Errors"),
			lambdaMetric("m2", "Invocations"),
		},
		EvaluationPeriods: aws.Int32(1), Threshold: aws.Float64(5), ComparisonOperator: types.ComparisonOperatorGreaterThanThreshold,
		TreatMissingData: aws.String("notBreaching"), AlarmActions: []string{topicARN},
	})
	_, err := cloudwatch.NewFromConfig(awsCfg).SetAlarmState(t.Context(), &cloudwatch.SetAlarmStateInput{
		AlarmName: aws.String(alarmName), StateValue: types.StateValueAlarm, StateReason: aws.String("testing the notification pipeline"),
	})
	ok(t, err, "SetAlarmState ALARM")

	msgs := drain(t, queueURL, 10*time.Second)
	if len(msgs) != 1 {
		t.Fatalf("notifications after SetAlarmState ALARM = %q, want one", bodies(msgs))
	}
	body := aws.ToString(msgs[0].Body)
	var n struct {
		AlarmName, NewStateValue string
		Trigger                  map[string]json.RawMessage
	}
	if err := json.Unmarshal([]byte(body), &n); err != nil || n.AlarmName != alarmName || n.NewStateValue != "ALARM" {
		t.Fatalf("notification = %s (%v), want %s in ALARM (cwa 5.1)", body, err, alarmName)
	}
	var period json.Number
	if raw := string(n.Trigger["Period"]); json.Unmarshal(n.Trigger["Period"], &period) != nil || period.String() != "60" {
		t.Errorf("Trigger.Period = %s, want the number 60, the period of every query (cwa 5.1)", raw)
	}
	for _, member := range []string{"MetricName", "Namespace", "StatisticType", "Statistic", "Unit", "Dimensions"} {
		if raw, present := n.Trigger[member]; present {
			t.Errorf("Trigger.%s = %s, want no such member for an alarm on Metrics (cwa 5.1)", member, raw)
		}
	}
	type query struct {
		ID         string `json:"Id"`
		Expression string
		MetricStat *struct {
			Metric struct {
				Dimensions            []map[string]string
				MetricName, Namespace string
			}
			Period int64
			Stat   string
		}
	}
	var metrics []query
	if err := json.Unmarshal(n.Trigger["Metrics"], &metrics); err != nil || len(metrics) != 3 {
		t.Fatalf("Trigger.Metrics = %s (%v), want the alarm's three queries (cwa 5.1)", n.Trigger["Metrics"], err)
	}
	byID := map[string]query{}
	for _, q := range metrics {
		byID[q.ID] = q
	}
	if e1 := byID["e1"]; e1.Expression != "m1/m2*100" || e1.MetricStat != nil {
		t.Errorf("Trigger.Metrics e1 = %+v, want the expression m1/m2*100", e1)
	}
	for id, metric := range map[string]string{"m1": "Errors", "m2": "Invocations"} {
		stat := byID[id].MetricStat
		if stat == nil || stat.Metric.Namespace != "AWS/Lambda" || stat.Metric.MetricName != metric || stat.Period != 60 || stat.Stat != "Sum" ||
			len(stat.Metric.Dimensions) != 1 || stat.Metric.Dimensions[0]["name"] != "FunctionName" || stat.Metric.Dimensions[0]["value"] != "orders" {
			t.Errorf("Trigger.Metrics %s = %s, want AWS/Lambda %s by FunctionName orders, Sum over 60 s (cwa 5.1)", id, n.Trigger["Metrics"], metric)
		}
	}
}

// The alarm notification end to end: an admin clock advance evaluates the
// alarm, which publishes through SNS to a raw SQS subscription exactly one
// notification in the cwa 5.1 schema; the later transition to
// INSUFFICIENT_DATA sends nothing, since the alarm has no
// InsufficientDataActions (cwa 7.1). The topic and queue policies are the
// documented grants (cwa 5.3, Notify_Users_Alarm_Changes; sns.md). Not
// parallel: it moves the clock every test shares.
func TestCloudWatchAlarmNotifiesThroughSNSOnClockAdvance(t *testing.T) {
	frozenClock(t)
	acct, rgn := account(t), region()
	alarmName := name(t, "notify")
	alarmARN := "arn:aws:cloudwatch:" + rgn + ":" + acct + ":alarm:" + alarmName
	topicARN := createTopic(t, name(t, "alarm-topic"), nil)
	_, err := sns.NewFromConfig(awsCfg).SetTopicAttributes(t.Context(), &sns.SetTopicAttributesInput{
		TopicArn: aws.String(topicARN), AttributeName: aws.String("Policy"),
		AttributeValue: aws.String(`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"Service":"cloudwatch.amazonaws.com"},` +
			`"Action":"SNS:Publish","Resource":"` + topicARN + `","Condition":{"ArnLike":{"aws:SourceArn":"` + alarmARN + `"}}}]}`),
	})
	ok(t, err, "SetTopicAttributes Policy")
	queueURL, _ := subscribeQueue(t, topicARN, name(t, "alarm-inbox"), nil, map[string]string{"RawMessageDelivery": "true"})
	_, err = sqsapi.NewFromConfig(awsCfg).SetQueueAttributes(t.Context(), &sqsapi.SetQueueAttributesInput{
		QueueUrl: aws.String(queueURL),
		Attributes: map[string]string{string(sqstypes.QueueAttributeNamePolicy): `{"Version":"2012-10-17","Statement":[{"Effect":"Allow",` +
			`"Principal":{"Service":"sns.amazonaws.com"},"Action":"sqs:SendMessage","Resource":"` + queueArn(t, queueURL) + `",` +
			`"Condition":{"ArnEquals":{"aws:SourceArn":"` + topicARN + `"}}}]}`},
	})
	ok(t, err, "SetQueueAttributes Policy")

	client := cloudwatch.NewFromConfig(awsCfg)
	metric := name(t, "load")
	// Data put without a Timestamp lines up with alarm windows (cwa 12.3).
	_, err = client.PutMetricData(t.Context(), &cloudwatch.PutMetricDataInput{
		Namespace: aws.String("Conformance"), MetricData: []types.MetricDatum{{MetricName: aws.String(metric), Value: aws.Float64(20)}},
	})
	ok(t, err, "PutMetricData")
	in := alarmInput(alarmName)
	in.MetricName, in.Threshold, in.AlarmActions = aws.String(metric), aws.Float64(10), []string{topicARN}
	putAlarm(t, in)

	advanceClock(t, time.Minute)
	msgs := drain(t, queueURL, 3*time.Second)
	if len(msgs) != 1 {
		t.Fatalf("notifications after the ALARM transition = %q, want one", bodies(msgs))
	}
	var n struct {
		AlarmName, AlarmArn, NewStateValue, OldStateValue string
		AWSAccountID                                      string `json:"AWSAccountId"`
		Trigger                                           struct{ MetricName, Namespace string }
	}
	if err := json.Unmarshal([]byte(aws.ToString(msgs[0].Body)), &n); err != nil {
		t.Fatalf("raw notification is not the cwa 5.1 JSON: %v: %s", err, aws.ToString(msgs[0].Body))
	}
	if n.AlarmName != alarmName || n.AlarmArn != alarmARN || n.NewStateValue != "ALARM" || n.OldStateValue != "INSUFFICIENT_DATA" ||
		n.AWSAccountID != acct || n.Trigger.MetricName != metric || n.Trigger.Namespace != "Conformance" {
		t.Errorf("notification = %+v (cwa 5.1)", n)
	}

	// cwa 3.4, 3.5: once the point has left the range the default missing
	// treatment goes to INSUFFICIENT_DATA, which runs no action here.
	advanceClock(t, 10*time.Minute)
	if a := describeAlarm(t, client, alarmName); a.StateValue != types.StateValueInsufficientData {
		t.Fatalf("after the point left the range: %s", a.StateValue)
	}
	if more := drain(t, queueURL, 3*time.Second); len(more) != 0 {
		t.Errorf("notifications after the INSUFFICIENT_DATA transition = %q, want none", bodies(more))
	}
}
