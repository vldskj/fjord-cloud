package domain

// StorageShare is a share of a file server that disks are kept on.
type StorageShare struct{ Server, Share string }
