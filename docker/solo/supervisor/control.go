package main

func startMigration(env []string) (*child, error) {
	return startChild("Release.migrate()", releaseBinary, []string{"eval", "SymmetryControl.Release.migrate()"}, env)
}

func startControl(env []string) (*child, error) {
	return startChild("symmetry_control", releaseBinary, []string{"start"}, env)
}
