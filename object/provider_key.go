package object

// HoldsProviderKey reports whether key is one the provider table holds. With no
// database there is no table.
func HoldsProviderKey(key string) bool {
	if adapter == nil || adapter.db == nil {
		return false
	}
	p, err := GetProviderByProviderKey(key, "en")
	return err == nil && p != nil
}
