package nodeplane

import (
	"testing"

	"github.com/billet-dev/billet/internal/nodeapi"
)

// EVERY COMBINATION OF WHAT CAN BE KNOWN, asked one by one: a machine is ended only on the ledger's
// proof, with GitHub answering and not saying busy, no job seen started since, and no hold. Busy
// wins over everything, and a fact nobody set keeps the machine.
func TestEveryAnswerAboutARunner(t *testing.T) {
	t.Parallel()

	overs := 0

	for asker := runnerAsker(0); asker < runnerAskers; asker++ {
		for hold := runnerHold(0); hold < runnerHolds; hold++ {
			for word := githubWord(0); word < githubWords; word++ {
				for _, ended := range []bool{false, true} {
					for _, started := range []bool{false, true} {
						f := runnerFacts{asker: asker, ended: ended, started: started, hold: hold, github: word}

						want := nodeapi.RunnerEndedUnknown

						switch {
						case word == githubBusy:
							want = nodeapi.RunnerEndedWorking
						case hold == holdOpen:
							want = nodeapi.RunnerEndedHeld
						case f == runnerFacts{asker: askerAdopted, ended: true, hold: holdNone, github: githubIdle},
							f == runnerFacts{asker: askerAdopted, ended: true, hold: holdNone, github: githubNone}:
							want = nodeapi.RunnerEndedOver
						}

						got := f.answer()
						if got != want {
							t.Errorf("%+v = %q, want %q", f, got, want)
						}

						if got == nodeapi.RunnerEndedOver {
							overs++
						}
					}
				}
			}
		}
	}

	if overs != 2 {
		t.Errorf("%d combinations end a machine, want 2", overs)
	}
}
