package cloudwatch

// Options are the CloudWatch settings; the zero value is AWS's behavior
// with no other service publishing metrics.
type Options struct {
	// Queues answers the AWS/SQS metrics alarm evaluations sample; wire.go
	// passes the SQS service. Nil leaves them without data.
	Queues QueueSampler
}
