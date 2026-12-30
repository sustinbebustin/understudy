package auth

import (
	"slices"

	"github.com/sustinbebustin/understudy/internal/aws"
	"github.com/sustinbebustin/understudy/internal/evidence"
	"github.com/sustinbebustin/understudy/internal/fidelity"
)

// globalRegion is aws-global, the pseudo-region of the aws partition's
// global endpoints. It is no region of the table (aws.Regions).
const globalRegion = "aws-global"

// signsGlobalRegion reports whether service is a signing name whose
// credential scope may name aws-global: the two global services whose SDK
// clients are built with the pseudo-region (sigv4-checksums-endpoints.md
// 1.4).
func signsGlobalRegion(service string) bool {
	return service == "iam" || service == "sts"
}

// resolveScopeRegion resolves the region a credential scope names for
// signing name service. A name the table holds is itself, and signedAs is
// empty. aws-global in a scope signed for IAM or STS is served in the
// default region, and signedAs carries the name as signed, which the
// signature covers. A table that lists aws-global among its extras keeps
// it a region of its own.
//
// Accepting aws-global is a leniency of understudy's own, an exception to
// the region validation of ADR 0012, and not AWS's recorded behaviour. An
// SDK client built with the pseudo-region, as AWS's Java samples build
// their IAM clients, signs us-east-1 on AWS by the services' endpoint rules
// and its region as given against an endpoint override
// (sigv4-checksums-endpoints.md 1.4), so no SDK sends this scope to AWS,
// and what IAM and STS answer it is unrecorded (recording queue AUTH-09).
// S3 was recorded refusing it (s3.md 3.2), so S3 and every other signing
// name stay refused. Each of the two services reports the choice as a
// fidelity switch (GlobalRegionSwitch).
func resolveScopeRegion(name, service string, regions aws.Regions) (region aws.Region, signedAs string, err error) {
	region, err = regions.Parse(name)
	if err != nil && name == globalRegion && signsGlobalRegion(service) {
		return aws.DefaultRegion(), name, nil
	}
	return region, "", err
}

// GlobalRegionSwitch is the switch <service>.sigv4.aws-global-scope of
// service, IAM or STS, governing ops, every operation of it a request
// reaches: a credential scope that names aws-global is served in the
// default region (resolveScopeRegion). It is labelled inferred and settled
// by no scenario, because AWS's answer to such a scope is unrecorded.
func GlobalRegionSwitch(service string, ops []string) fidelity.Entry {
	served := aws.DefaultRegion().String()
	return fidelity.Switch[string]{
		Name:   service + ".sigv4.aws-global-scope",
		Value:  "served-in-" + served,
		Label:  evidence.Inferred,
		Ref:    "docs/research/sigv4-checksums-endpoints.md#1.4",
		Record: "AUTH-09",
		Ops:    slices.Clone(ops),
		Settles: fidelity.NoScenario{
			Reason: "unrecorded: what AWS answers a request whose credential scope names the region " + globalRegion +
				" and the service " + service + " (AUTH-09); no SDK sends one to AWS, where a client built with the pseudo-region signs " + served +
				" by the service's endpoint rules, and against an endpoint override it signs its region as given. understudy serves the request in " +
				served + " as a leniency of its own, verifying the signature against the scope as sent, whatever AWS answers; " +
				"S3, which AWS was recorded refusing with this scope (s3.md 3.2), and every other service still refuse it",
		},
	}.Entry()
}
