// Package impl contains the built-in step processors. Each step's options are
// described by a JSON Schema in schemas/<name>-<kind>.json.
package impl

import (
	"dif/internal/mapping"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"slices"
	"strconv"
	"strings"

	stepdef "dif/steps/definition"
	"dif/steps/registry"
)

//go:embed schemas/*.json
var schemas embed.FS

// exampleFiles are the catalog's examples of the built-in steps: the files
// examples/<name>-<kind>/<n>-<slug>.dil, each a complete DIL text document
// whose first line, a comment, is its title.
//
//go:embed examples
var exampleFiles embed.FS

// Enterprise Integration Patterns the built-in steps implement.
const (
	contentBasedRouter       = "Content-Based Router"
	messageFilter            = "Message Filter"
	splitter                 = "Splitter"
	aggregator               = "Aggregator"
	composedMessageProcessor = "Composed Message Processor"
	recipientList            = "Recipient List"
	wireTap                  = "Wire Tap"
	contentEnricher          = "Content Enricher"
	deadLetterChannel        = "Dead Letter Channel"
	pointToPointChannel      = "Point-to-Point Channel"
	pollingConsumer          = "Polling Consumer"
	throttler                = "Throttler"
	contentFilter            = "Content Filter"
	messageTranslator        = "Message Translator"
	eventMessage             = "Event Message"
	requestReply             = "Request-Reply"
)

// Register adds the built-in steps to r.
func Register(r *registry.Registry) error {
	builtins := []struct {
		name, kind, pattern string
		new                 func(string, stepdef.Params) (stepdef.Processor, error)
		aliases             []string // other names of the same step, sharing its schema
	}{
		{"timer", stepdef.Source, "", newTimerSource, nil},
		{"file", stepdef.Source, pollingConsumer, newFileSource, nil},
		{"message", stepdef.Source, "", newMessageSource, nil},
		{"https", stepdef.Source, requestReply, newHTTPSSource, nil},
		{"rest", stepdef.Source, requestReply, newRestSource, nil},
		{"restopenapi", stepdef.Source, requestReply, newRestOpenAPISource, nil},
		{"queue", stepdef.Source, pointToPointChannel, newQueueSource, nil},
		{"reply", stepdef.Source, requestReply, newReplySource, nil},
		{"request", stepdef.Action, requestReply, newRequestAction, nil},
		{"reply", stepdef.Sink, requestReply, newReplySink, nil},
		{"topic", stepdef.Source, "Publish-Subscribe Channel", newTopicSource, nil},
		{"event", stepdef.Source, "Publish-Subscribe Channel", newEventSource, nil},
		{"subscribe", stepdef.Source, "Publish-Subscribe Channel", newSubscribeSource, nil},
		{"googledrive", stepdef.Source, pollingConsumer, newDriveSource, nil},
		{"ftp", stepdef.Source, pollingConsumer, newRemoteSource(ftpProtocol), nil},
		{"ftps", stepdef.Source, pollingConsumer, newRemoteSource(ftpsProtocol), nil},
		{"sftp", stepdef.Source, pollingConsumer, newRemoteSource(sftpProtocol), nil},
		{"smb", stepdef.Source, pollingConsumer, newRemoteSource(smbProtocol), nil},
		{"imaps", stepdef.Source, pollingConsumer, newIMAPSSource, nil},
		{"as2", stepdef.Source, requestReply, newAS2Source, nil},
		{"flowlink", stepdef.Source, "", newFlowLinkSource, []string{"flowlink-async"}},
		{"service", stepdef.Source, requestReply, newServiceSource, nil},
		{"repeater", stepdef.Source, "", newTimerSource, nil},
		{"quartz", stepdef.Source, "", newQuartzSource, nil},
		{"counter", stepdef.Source, "", newCounterSource, nil},
		{"log", stepdef.Action, "", newLogAction, nil},
		{"setbody", stepdef.Action, "", newSetBodyAction, nil},
		{"mapper", stepdef.Action, messageTranslator, newMapperAction, nil},
		{"setheader", stepdef.Action, "", newSetHeaderAction, nil},
		{"setvar", stepdef.Action, "", newSetVarAction, nil},
		{"removevar", stepdef.Action, contentFilter, newRemoveVarAction, nil},
		{"passthrough", stepdef.Action, "", newPassthrough, nil},
		{"setheaders", stepdef.Action, "", newSetHeadersAction, nil},
		{"base64totext", stepdef.Action, messageTranslator, newBase64ToTextAction, nil},
		{"base64tobinary", stepdef.Action, messageTranslator, newBase64ToBinaryAction, nil},
		{"texttobase64", stepdef.Action, messageTranslator, newTextToBase64Action, []string{"binarytobase64"}},
		{"setbodyasstring", stepdef.Action, messageTranslator, newSetBodyAsStringAction, nil},
		{"https", stepdef.Action, "", newHTTPSAction, nil},
		{"rest", stepdef.Action, requestReply, newRestAction, nil},
		{"restopenapi", stepdef.Action, requestReply, newRestOpenAPIAction, nil},
		{"aws-s3", stepdef.Action, "", newAWSS3Action, nil},
		{"openai", stepdef.Action, "", newAIAction("openai"), nil},
		{"langchain4jchat", stepdef.Action, "", newAIAction("langchain4jchat"), nil},
		{"langchain4jagent", stepdef.Action, "", newAIAction("langchain4jagent"), nil},
		{"springaichat", stepdef.Action, "", newAIAction("springaichat"), nil},
		{"graphql", stepdef.Action, requestReply, newGraphQLAction, nil},
		{"smtp", stepdef.Action, "", newSMTPAction(false), nil},
		{"googledrive", stepdef.Action, "", newDriveAction, nil},
		{"flowlink", stepdef.Action, "", newFlowLinkAction, []string{"flowlink-async"}},
		{"service", stepdef.Action, requestReply, newServiceAction, nil},
		{"queue", stepdef.Action, pointToPointChannel, newQueueAction, nil},
		{"topic", stepdef.Action, "Publish-Subscribe Channel", newTopicAction, nil},
		{"removeheaders", stepdef.Action, contentFilter, newRemoveHeadersAction, nil},
		{"replace", stepdef.Action, messageTranslator, newReplaceAction, nil},
		{"simplereplace", stepdef.Action, messageTranslator, newSimpleReplaceAction, nil},
		{"zip", stepdef.Action, messageTranslator, newZipAction, nil},
		{"unzip", stepdef.Action, messageTranslator, newUnzipAction, nil},
		{"throttle", stepdef.Action, throttler, newThrottleAction, nil},
		{"encoder", stepdef.Action, messageTranslator, newEncoderAction, nil},
		{"xmltojson", stepdef.Action, messageTranslator, newXMLToJSONAction, nil},
		{"jsontoxml", stepdef.Action, messageTranslator, newJSONToXMLAction, nil},
		{"xmltojsonsimple", stepdef.Action, messageTranslator, newXMLToJSONSimpleAction, nil},
		{"jsontoxmlsimple", stepdef.Action, messageTranslator, newJSONToXMLSimpleAction, nil},
		{"csvtoxml", stepdef.Action, messageTranslator, newCSVToXMLAction, nil},
		{"xmltocsv", stepdef.Action, messageTranslator, newXMLToCSVAction, nil},
		{"editoxml", stepdef.Action, messageTranslator, newEDIToXMLAction, nil},
		{"xmltoedi", stepdef.Action, messageTranslator, newXMLToEDIAction, nil},
		{"xmltoedifact", stepdef.Action, messageTranslator, newXMLToEDIFACTAction, nil},
		{"edifacttoxml", stepdef.Action, messageTranslator, newEDIFACTToXMLAction, nil},
		{"docconverter", stepdef.Action, messageTranslator, newDocConverterAction, nil},
		{"xslt", stepdef.Action, messageTranslator, newXSLTAction, nil},
		{"velocity", stepdef.Action, messageTranslator, newVelocityAction, nil},
		{"xmlvalidator", stepdef.Action, "", newXMLValidatorAction, nil},
		{"schematron", stepdef.Action, "", newSchematronAction, nil},
		{"soap", stepdef.Action, requestReply, newSOAPAction, nil},
		{"as2", stepdef.Action, requestReply, newAS2Action, nil},
		{"sql", stepdef.Action, "", newSQLAction, nil},
		{"sql2", stepdef.Action, "", newSQL2Action, nil},
		{"formtoxml", stepdef.Action, messageTranslator, newFormToXMLAction, nil},
		{"flv", stepdef.Action, messageTranslator, newFlvAction, nil},
		{"exceltoxml", stepdef.Action, messageTranslator, newExcelToXMLAction, nil},
		{"xmltoexcel", stepdef.Action, messageTranslator, newXMLToExcelAction, nil},
		{"encrypt", stepdef.Action, messageTranslator, newEncryptAction, nil},
		{"pdftotext", stepdef.Action, messageTranslator, newPDFToTextAction, nil},
		{"headerstopdf", stepdef.Action, messageTranslator, newHeadersToPdfAction, nil},
		{"jolt", stepdef.Action, messageTranslator, newJoltAction, nil},
		{"jslt", stepdef.Action, messageTranslator, newJSLTAction, nil},
		{"jsonata", stepdef.Action, messageTranslator, newJSONataAction, nil},
		{"multipart", stepdef.Action, messageTranslator, newMultipartAction, nil},
		{"validate", stepdef.Action, "", newValidateAction, nil},
		{"jsonvalidator", stepdef.Action, "", newJSONValidator, nil},
		{"fileenrich", stepdef.Action, contentEnricher, newFileEnrichAction, nil},
		{"ftpenrich", stepdef.Action, contentEnricher, newRemoteEnrich(ftpProtocol), nil},
		{"ftpsenrich", stepdef.Action, contentEnricher, newRemoteEnrich(ftpsProtocol), nil},
		{"sftpenrich", stepdef.Action, contentEnricher, newRemoteEnrich(sftpProtocol), nil},
		{"smb", stepdef.Action, "", sinkAsAction(newRemoteSink(smbProtocol)), nil},
		{"smbenrich", stepdef.Action, contentEnricher, newRemoteEnrich(smbProtocol), nil},
		{"settenantvariable", stepdef.Action, "", newSetTenantVariableAction, nil},
		{"gettenantvariable", stepdef.Action, "", newGetTenantVariableAction, nil},
		{"removetenantvariable", stepdef.Action, "", newRemoveTenantVariableAction, nil},
		{"store", stepdef.Action, "", newStoreAction, nil},
		{"view", stepdef.Action, "", newViewAction, nil},
		{"setcookie", stepdef.Action, "", newSetCookieAction, nil},
		{"removecookie", stepdef.Action, "", newRemoveCookieAction, nil},
		{"setoneway", stepdef.Action, eventMessage, newSetOneWayAction, []string{"setfireandforget"}},
		{"setrequestreply", stepdef.Action, requestReply, newSetRequestReplyAction, []string{"settwoways", "setrequestandreply"}},
		{"return", stepdef.Action, requestReply, newReturnAction, nil},
		{"setuuid", stepdef.Action, "", newSetUUIDAction, nil},
		{"setbodybyheader", stepdef.Action, "", newSetBodyByHeaderAction, nil},
		{"setheaderbybody", stepdef.Action, "", newSetHeaderByBodyAction, nil},
		{"delay", stepdef.Action, "", newDelayAction, nil},
		{"logger", stepdef.Action, "", newLoggerAction, nil},
		{"simplevalidator", stepdef.Action, "", newSimpleValidator, nil},
		{"guard", stepdef.Action, "", newGuardAction, nil},
		{"wiretap", stepdef.Router, wireTap, newWireTapRouter, nil},
		{"recipient", stepdef.Router, recipientList, newRecipientRouter, nil},
		{"content", stepdef.Router, contentBasedRouter, newContentRouter, nil},
		{"if", stepdef.Router, contentBasedRouter, newContentRouter, nil},
		{"loop", stepdef.Router, "", newLoopRouter, nil},
		{"dowhile", stepdef.Router, "", newDoWhileRouter, nil},
		{"wastebin", stepdef.Router, "", newWastebin, nil},
		{"filter", stepdef.Router, messageFilter, newFilterRouter, nil},
		{"split", stepdef.Router, splitter, newSplitRouter, nil},
		{"splitwithnamespace", stepdef.Router, splitter, newSplitWithNamespaceRouter, nil},
		{"enrich", stepdef.Router, contentEnricher, newEnrichRouter, nil},
		{"aggregate", stepdef.Router, aggregator, newAggregateRouter, nil},
		{"idempotent", stepdef.Router, "Idempotent Receiver", newIdempotentRouter, nil},
		{"splitandaggregate", stepdef.Router, composedMessageProcessor, newSplitAndAggregateRouter, nil},
		{"splitandaggregatewithnamespace", stepdef.Router, composedMessageProcessor, newSplitAndAggregateWithNamespaceRouter, nil},
		{"file", stepdef.Sink, "", newFileSink, nil},
		{"deadletter", stepdef.Sink, deadLetterChannel, newDeadLetterSink, nil},
		{"wastebin", stepdef.Sink, "", newWastebinSink, nil},
		{"oauth2token", stepdef.Sink, "", newOAuth2TokenSink, nil},
		{"ftp", stepdef.Sink, "", newRemoteSink(ftpProtocol), nil},
		{"ftps", stepdef.Sink, "", newRemoteSink(ftpsProtocol), nil},
		{"sftp", stepdef.Sink, "", newRemoteSink(sftpProtocol), nil},
		{"smb", stepdef.Sink, "", newRemoteSink(smbProtocol), nil},
		{"service", stepdef.Sink, pointToPointChannel, newServiceSink, nil},
	}
	used := map[string]bool{} // the directories of examples of the steps
	for _, b := range builtins {
		// Every built-in step may refer to its flow, and to the stores and views
		// of its runtime, in an expression.
		bindings := []string{FlowRuntimeKey, mapping.FunctionsBindingKey, stepdef.StoresBinding, stepdef.ViewsBinding, ChannelRuntimeKey}
		switch b.name {
		case "mapper":
			bindings = append(bindings, mapping.BindingKey)
		case "service":
			bindings = append(bindings, ChannelRuntimeKey, mapping.ServiceBindingKey)
		case "view":
			bindings = append(bindings, stepdef.ViewReaderBinding)
		case "queue", "topic", "event", "subscribe", "flowlink", "deadletter", "idempotent", "request", "reply":
			bindings = append(bindings, ChannelRuntimeKey)
		}
		schema, err := schemas.ReadFile("schemas/" + b.name + "-" + b.kind + ".json")
		if err != nil {
			return err
		}
		caps, err := declaredCapabilities(b.name, b.kind)
		if err != nil {
			return err
		}
		examples, err := stepExamples(b.name, b.kind)
		if err != nil {
			return err
		}
		used[b.name+"-"+b.kind] = true
		for _, name := range append([]string{b.name}, b.aliases...) {
			d := stepdef.Definition{Name: name, Kind: b.kind, Schema: schema, Pattern: b.pattern, RuntimeBindings: bindings, Connection: stepConnections[name+"/"+b.kind], New: b.new, Effect: stepEffects[b.name+"/"+b.kind], Exchanges: stepExchanges[b.name+"/"+b.kind], Capabilities: caps, Channels: stepChannels[b.name+"/"+b.kind]}
			if name == b.name {
				d.Examples = examples
			} else {
				d.AliasOf = b.name // its examples are those of b.name
			}
			if err := r.Register(d); err != nil {
				return err
			}
		}
	}
	if err := unusedExamples(used); err != nil {
		return err
	}

	// smtps is smtp with TLS from the start, so it shares smtp's schema.
	schema, err := schemas.ReadFile("schemas/smtp-action.json")
	if err != nil {
		return err
	}
	caps, err := declaredCapabilities("smtps", stepdef.Action)
	if err != nil {
		return err
	}
	return r.Register(stepdef.Definition{Name: "smtps", Kind: stepdef.Action, Schema: schema, Connection: stepConnections["smtps/"+stepdef.Action], New: newSMTPAction(true), Effect: stepEffects["smtps/"+stepdef.Action], Capabilities: caps})
}

// stepExamples returns the examples of a built-in step, the files of
// examples/<name>-<kind>/ in the order of the number their names start with.
// The first line of a file is "# <title>". Line ends are made "\n", so that an
// example reads the same whatever a checkout did to them.
func stepExamples(name, kind string) ([]stepdef.Example, error) {
	dir := "examples/" + name + "-" + kind
	entries, err := fs.ReadDir(exampleFiles, dir)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	type numbered struct {
		n    int
		file string
	}
	var files []numbered
	for _, e := range entries {
		prefix, _, _ := strings.Cut(e.Name(), "-")
		n, err := strconv.Atoi(prefix)
		if e.IsDir() || path.Ext(e.Name()) != ".dil" || err != nil || n < 1 {
			return nil, fmt.Errorf("example %s/%s: want a file <n>-<slug>.dil", dir, e.Name())
		}
		files = append(files, numbered{n, e.Name()})
	}
	slices.SortFunc(files, func(a, b numbered) int { return a.n - b.n })
	examples := make([]stepdef.Example, 0, len(files))
	for i, f := range files {
		if f.n != i+1 {
			return nil, fmt.Errorf("examples %s: want them numbered 1, 2, 3, ...; %s is not %d", dir, f.file, i+1)
		}
		data, err := exampleFiles.ReadFile(dir + "/" + f.file)
		if err != nil {
			return nil, err
		}
		text := strings.ReplaceAll(string(data), "\r\n", "\n")
		first, _, _ := strings.Cut(text, "\n")
		title, ok := strings.CutPrefix(first, "#")
		if title = strings.TrimSpace(title); !ok || title == "" {
			return nil, fmt.Errorf("example %s/%s: its first line must be \"# <title>\"", dir, f.file)
		}
		examples = append(examples, stepdef.Example{Title: title, DIL: text})
	}
	return examples, nil
}

// unusedExamples fails for a directory of examples that is not of a built-in
// step, such as one with a typing error in its name.
func unusedExamples(used map[string]bool) error {
	entries, err := fs.ReadDir(exampleFiles, "examples")
	if err != nil {
		return err
	}
	for _, e := range entries {
		if !used[e.Name()] {
			return fmt.Errorf("examples/%s: no built-in step <name>-<kind> has that name", e.Name())
		}
	}
	return nil
}

// declaredCapabilities returns the capabilities of a built-in step; every
// built-in step must declare them, so that a policy can tell what it touches.
func declaredCapabilities(name, kind string) (func(stepdef.Params) []stepdef.Capability, error) {
	caps := stepCapabilities[name+"/"+kind]
	if caps == nil {
		return nil, fmt.Errorf("register step %s (%s): it declares no capabilities; add it to stepCapabilities in capabilities.go", name, kind)
	}
	return caps, nil
}
