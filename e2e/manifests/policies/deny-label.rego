# Conftest policy mounted into kubechecks for the e2e suite: a ConfigMap
# labelled e2e.kubechecks.io/deny=true fails the check.
package main

deny contains msg if {
	input.kind == "ConfigMap"
	input.metadata.labels["e2e.kubechecks.io/deny"] == "true"
	msg := sprintf("ConfigMap %s carries the e2e deny label", [input.metadata.name])
}
