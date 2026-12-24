package worker

// peopleHostFeatures: a Windows system install runs no --here jobs (its
// service account can't act as the person), so only its own tools count.
func peopleHostFeatures() []string { return nil }

// runHereShell: a Windows system install runs no --here job as a person.
func runHereShell([]string) int { return 2 }

// Only a Linux VM's takt is asked to stop a job in it.
func runVMStop([]string) int { return 2 }

// A job's processes are its Job Object's here.
func runMarks([]string) int { return 2 }
