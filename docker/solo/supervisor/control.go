package main

func migrate(env []string) error {
	return runToCompletion("Release.migrate()", releaseBinary, []string{"eval", "SymmetryControl.Release.migrate()"}, env)
}

func startControl(env []string) (*child, error) {
	return startChild("symmetry_control", releaseBinary, []string{"start"}, env)
}
