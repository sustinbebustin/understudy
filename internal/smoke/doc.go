// Package smoke holds the in-repo smoke test, built with the smoke tag
// (`just smoke`). It builds the binary, starts `understudy serve` on
// 127.0.0.1:0 with a ready file, a frozen clock, seed 1 and the TLS
// listener, and drives a few raw HTTP requests per service with net/http:
// SQS, DynamoDB, DynamoDB Streams and Step Functions over awsJson1_0, SNS
// publishing to the queue over awsQuery with the delivery asserted in the
// journal, S3 over restXml (a checksum header over HTTP, an aws-chunked
// trailer body over TLS, SSE-KMS), Lambda, EventBridge Scheduler and API
// Gateway HTTP and REST APIs over restJson1, CloudWatch Logs, Secrets
// Manager, KMS, EventBridge, Kinesis, Parameter Store and ECR over
// awsJson1_1, IAM and STS over awsQuery, CloudWatch alarms over awsJson1_0 and
// rpcv2Cbor, an SES email identity over awsQuery, an SES v2 domain identity
// over restJson1, and the default VPC and a security group of EC2 over
// ec2Query. It then asks `understudy iam policy` for the smoke principal's
// policy and reads the coverage report.
//
// With the docker tag as well, the workload invokes its zip function on a
// provided.al2023 runtime, directly and through the HTTP and REST APIs'
// execute-api path fallback (without Docker those requests answer 501
// naming Docker), and runs again against understudy inside the image built
// from the repository's Dockerfile, with the Docker socket mounted: the
// InContainer topology.
//
// Choices this package makes:
//
//   - Requests are signed with the access key "test", so every call is the
//     default account's root, the principal whose policy is asked for.
//   - The emulator runs with the test's environment minus UNDERSTUDY_* and
//     AWS_* variables, in an empty working directory, so no configuration
//     of the machine changes what it does. Without the docker tag it runs
//     with --docker disabled, so it starts no container and DynamoDB and
//     DynamoDB Streams answer 501 saying DynamoDB Local needs Docker; under
//     the docker tag DynamoDB lists tables through DynamoDB Local and
//     DynamoDB Streams lists none.
//   - The test trusts the authority behind the TLS listener's certificate
//     by reading it from a first handshake, then verifies every request
//     against it.
//   - The in-container run leaves out the TLS step, since the image is
//     started without the TLS listener.
//   - Under the docker tag the function answers with its container's
//     hostname, which Docker sets to the container id. After the graceful
//     stop (SIGINT on the host, SIGTERM from docker stop) no container
//     carrying that container's understudy.dev/instance label may remain,
//     which covers the function environments and DynamoDB Local.
package smoke
