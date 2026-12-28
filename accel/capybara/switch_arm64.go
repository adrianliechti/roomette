package capybara

import "github.com/adrianliechti/roomette/internal/hostcpu"

func canSwitch(uint64) bool { return hostcpu.TranslatedZeroBlock() }
