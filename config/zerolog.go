package config

import (
	"io"
	"os"

	"github.com/coreos/go-systemd/v22/journal"
	"github.com/rs/zerolog"
	"github.com/rs/zerolog/journald"
	"github.com/rs/zerolog/log"
	"github.com/spf13/viper"
)

var (
	zerologInitDone         bool // to prevent zerolog to be initialized twice in specific situations (like parsing error of viper configuration file)
	ZeroLogJournalDDisabled bool // used by viper to store the status of the --disable-journal-logger flag
	ZeroLogNoColor          bool // used by viper to store the status of the --no-color flag
	ZeroLogEnableJSONLogger bool // used by viper to store the status of the --enable-json-logger flag
)

func init() {
	// UNIX Time is faster and smaller than most timestamps
	// If you set zerolog.TimeFieldFormat to an empty string,
	// logs will write with UNIX time
	zerolog.TimeFieldFormat = zerolog.TimeFormatUnix
}

func InitZeroLog() {
	if !zerologInitDone {
		// Flags set these directly; the config file and environment reach them via viper.
		ZeroLogJournalDDisabled = ZeroLogJournalDDisabled || viper.GetBool("disable-journal-logger")
		ZeroLogNoColor = ZeroLogNoColor || viper.GetBool("no-color")
		ZeroLogEnableJSONLogger = ZeroLogEnableJSONLogger || viper.GetBool("enable-json-logger")

		var output io.Writer
		output = os.Stderr
		if !ZeroLogEnableJSONLogger {
			output = zerolog.ConsoleWriter{Out: os.Stderr, NoColor: ZeroLogNoColor}
		}
		journalErr, err := journal.StderrIsJournalStream()
		if err != nil {
			panic(err)
		}
		if ZeroLogJournalDDisabled || !journal.Enabled() {
			log.Logger = log.Output(output)
			log.Debug().Msg("Enabled console writer")
		} else if journalErr {
			journalWriter := journald.NewJournalDWriter()
			log.Logger = log.Output(journalWriter)
			log.Debug().Msg("Enabled journald writer")
		} else {
			journalWriter := journald.NewJournalDWriter()
			multi := io.MultiWriter(output, journalWriter)
			log.Logger = log.Output(multi)
			log.Debug().Msg("Enabled console & journald writer")
		}
		zerologInitDone = true
	}
}
