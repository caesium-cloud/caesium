// The Caesium reagents module is a deliberately separate Go module. The
// reagent images are Terraform-aware (spec §6.7 — terraform-exec +
// terraform-json), and Caesium
// core must stay unaware of HCL, so those dependencies never enter the root
// module's go.mod/go.sum. Nothing here may import
// github.com/caesium-cloud/caesium/... : the contract between the two is the
// stdout marker protocol, not a Go API.
module github.com/caesium-cloud/caesium/reagents

go 1.27.5

require (
	github.com/hashicorp/terraform-exec v0.26.0
	github.com/hashicorp/terraform-json v0.29.0
	gopkg.in/yaml.v3 v3.0.1
)

require (
	github.com/apparentlymart/go-textseg/v15 v15.0.0 // indirect
	github.com/apparentlymart/go-textseg/v17 v17.0.1 // indirect
	github.com/hashicorp/go-version v1.9.0 // indirect
	github.com/zclconf/go-cty v1.20.0 // indirect
	golang.org/x/text v0.45.0 // indirect
)
