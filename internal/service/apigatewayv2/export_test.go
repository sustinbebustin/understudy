package apigatewayv2

// SelectStage is API.selectStage, for a test that gives front values the
// apigatewayv2.front.answers switch does not hold.
func SelectStage(a *API, front *FrontAnswers, path, method string) (Stage, string, bool) {
	return a.selectStage(front, path, method)
}
