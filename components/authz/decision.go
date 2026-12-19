package authz

// Decision is the outcome of one authorization check together with the policy
// rule that decided it. Request is a shallow copy of the check's request
// values. Explain is a copy of the matched rule in the same form
// EnforceWithExplain returns; it is empty when no rule matched.
// Decision 描述一次授权检查的结果及其命中策略规则。
// Request 是检查入参的浅拷贝；Explain 是命中规则的副本（形式与
// EnforceWithExplain 的返回值一致），没有规则命中时为空。
type Decision struct {
	Request []any
	Allowed bool
	Explain []string
}
