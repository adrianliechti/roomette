package capybara

import "github.com/adrianliechti/roomette/internal/hostcpu"

func canSwitch() bool { return hostcpu.TranslatedZeroBlock() }
