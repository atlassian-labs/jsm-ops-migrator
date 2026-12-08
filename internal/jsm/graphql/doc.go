// Package graphql is the Atlassian GraphQL API client: the general part of
// every call to a site's /gateway/api/graphql, made with the Atlassian
// account email and API token. The packages that call it, such as the
// services step, write the documents they send and define the types they
// decode; graphql knows no operation.
//
// The API answers 200 whatever becomes of the operation. It reports a failure
// among the answer's errors, and a mutation reports its own outcome in its
// payload. Both become errors that wrap the httperr sentinel a REST call with
// the same status would give, so a caller tells a refused change from one
// whose outcome is unknown the same way for every API.
package graphql
