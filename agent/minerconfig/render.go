package minerconfig

// Wallet carries whatever a given miner profile's templates reference.
// Secondary and AccessToken are simply unused by profiles that don't
// template them in.
type Wallet struct {
	Primary     string
	Secondary   string // e.g. WildRig-Multi's pearlhash+nock dual mining
	AccessToken string // e.g. qli's pool-account JWT, not derivable from the wallet
}
