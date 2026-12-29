package cloudwatch

// Options are the CloudWatch settings and the services it reads; the zero
// value samples no queue.
type Options struct {
	// Queues answers the AWS/SQS metrics alarm evaluations sample; wire.go
	// passes the SQS service. Nil leaves them without data.
	Queues QueueSampler
}
