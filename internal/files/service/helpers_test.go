package service

import "sacabox/internal/manifest"

func manifestFiles() manifest.Files {
	return manifest.Files{Enable: true, MaxEntries: 10, MaxObjects: 3,
		Compartments: map[string]manifest.Compartment{"dev": {Access: "readwrite", QuotaBytes: 10}}}
}
