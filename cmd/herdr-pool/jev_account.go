package main

// canUseJev reports whether this account can supply OpenCode Go/Zen credentials
// to JEV. Legacy accounts without an explicit AllowJev value stay enabled.
func (a Account) canUseJev() bool {
	return isRouterOpencodeAccount(a) && !a.Pending && (a.AllowJev == nil || *a.AllowJev)
}

// jevStatusValue exposes the effective setting only for native OpenCode
// accounts, including explicit false values. Unsupported account types omit it.
func jevStatusValue(a Account) *bool {
	if !isRouterOpencodeAccount(a) {
		return nil
	}
	v := a.AllowJev == nil || *a.AllowJev
	return &v
}
