package wsHandler

import (
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/pixlise/core/v4/api/filepaths"
	"github.com/pixlise/core/v4/api/ws/wsHelpers"
	"github.com/pixlise/core/v4/core/utils"
	protos "github.com/pixlise/core/v4/generated-protos"
	"google.golang.org/protobuf/proto"
)

func HandleSpectrumAggregateReq(req *protos.SpectrumAggregateReq, hctx wsHelpers.HandlerContext) (*protos.SpectrumAggregateResp, error) {
	exprPB, indexes, err := beginDatasetFileReqForRange(req.ScanId, req.Entries, hctx)
	if err != nil {
		return nil, err
	}

	bulkSums, maxValues, warnings, err := wsHelpers.GenerateAggregateSpectrum(indexes, req.Detectors, req.ReadType, req.BulkSum, req.MaxValue, exprPB)
	if err != nil {
		return nil, err
	}

	if len(warnings) > 0 {
		hctx.Svcs.Log.Errorf("Requesting aggregate spectra for scan %v, detectors: [%v], readType: %v, bulk: %v, max: %v resulted in warnings:\n  %v",
			req.ScanId, strings.Join(req.Detectors, ","), req.ReadType, req.BulkSum, req.MaxValue, strings.Join(warnings, ", "))
	}

	result := &protos.SpectrumAggregateResp{BulkSpectra: []*protos.Spectrum{}, MaxSpectra: []*protos.Spectrum{}}
	// Return in alphabetical order for easier unit testing
	keys := utils.GetMapKeys(bulkSums)
	sort.Strings(keys) // For deterministic output/tests
	for _, k := range keys {
		result.BulkSpectra = append(result.BulkSpectra, bulkSums[k])
	}
	keys = utils.GetMapKeys(maxValues)
	sort.Strings(keys) // For deterministic output/tests
	for _, k := range keys {
		result.MaxSpectra = append(result.MaxSpectra, maxValues[k])
	}

	return result, nil
}

func HandleSpectrumReq(req *protos.SpectrumReq, hctx wsHelpers.HandlerContext) (*protos.SpectrumResp, error) {
	exprPB, indexes, err := beginDatasetFileReqForRange(req.ScanId, req.Entries, hctx)
	if err != nil {
		return nil, err
	}

	detectorIdIdx, readtypeIdx := wsHelpers.GetScanMetaIndexes(exprPB)

	spectra := []*protos.Spectra{}

	for _, c := range indexes {
		detectorSpectra := []*protos.Spectrum{}
		for _, detector := range exprPB.Locations[c].Detectors {
			spectrum, err := convertSpectrum(detector, exprPB.MetaLabels, exprPB.MetaTypes, detectorIdIdx, readtypeIdx)
			if err != nil {
				return nil, fmt.Errorf("%v for spectrum at idx: %v", err, c)
			}

			detectorSpectra = append(detectorSpectra, spectrum)
		}
		spectra = append(spectra, &protos.Spectra{Spectra: detectorSpectra})
	}

	// For now, all our spectra are 4096 but in time if we have other detectors, we should be able to send back
	// the channel count based on the detector here...
	channelCount := uint32(wsHelpers.SpectrumDefaultChannelCount)

	result := &protos.SpectrumResp{
		TimeStampUnixSec:     uint32(exprPB.ImportTimeStampUnixSec),
		SpectraPerLocation:   spectra,
		ChannelCount:         channelCount,
		NormalSpectraForScan: uint32(exprPB.NormalSpectra),
		DwellSpectraForScan:  uint32(exprPB.DwellSpectra),
	}

	for c, label := range exprPB.MetaLabels {
		if label == "LIVETIME" {
			result.LiveTimeMetaIndex = uint32(c)
			break
		}
	}

	// If bulk or max spectra are required... find & return those too
	if req.BulkSum || req.MaxValue {
		bulkSpectra, maxSpectra, err := getBulkMaxSpectra(req.BulkSum, req.MaxValue, exprPB, detectorIdIdx, readtypeIdx)
		if err != nil {
			return nil, err
		}

		result.BulkSpectra = bulkSpectra
		result.MaxSpectra = maxSpectra
	}

	return result, nil
}

// Returns array of bulk, array of max, error
func getBulkMaxSpectra(getBulk bool, getMax bool,
	exprPB *protos.Experiment,
	detectorIdIdx int,
	readtypeIdx int) ([]*protos.Spectrum, []*protos.Spectrum, error) {
	bulkSpectra := []*protos.Spectrum{}
	maxSpectra := []*protos.Spectrum{}

	for c, loc := range exprPB.Locations {
		for _, detector := range loc.Detectors {
			for _, m := range detector.Meta {
				if m.LabelIdx == int32(readtypeIdx) {
					// Verify type
					if t := exprPB.MetaTypes[m.LabelIdx]; t == protos.Experiment_MT_STRING {
						// These are hard-coded string values
						switch m.Svalue {
						case "BulkSum":
							if getBulk {
								spectrum, err := convertSpectrum(detector, exprPB.MetaLabels, exprPB.MetaTypes, detectorIdIdx, readtypeIdx)
								if err != nil {
									return nil, nil, err
								}
								bulkSpectra = append(bulkSpectra, spectrum)
								break
							}
						case "MaxValue":
							if getMax {
								spectrum, err := convertSpectrum(detector, exprPB.MetaLabels, exprPB.MetaTypes, detectorIdIdx, readtypeIdx)
								if err != nil {
									return nil, nil, err
								}
								maxSpectra = append(maxSpectra, spectrum)
								break
							}
						}
					} else {
						return nil, nil, fmt.Errorf("Unexpected %v when reading spectrum type for spectrum at idx: %v", t, c)
					}
				}
			}
		}

		// At this point, if we've what we're after, stop. We assume that ALL detectors bulk or max spectra will only be defined
		// in a single location.
		if (!getBulk || getBulk && len(bulkSpectra) > 0) &&
			(!getMax || getMax && len(maxSpectra) > 0) {
			break
		}
	}

	return bulkSpectra, maxSpectra, nil
}

func convertSpectrum(
	detector *protos.Experiment_Location_DetectorSpectrum,
	metaLabels []string,
	metaTypes []protos.Experiment_MetaDataType,
	detectorIdIdx int,
	readtypeIdx int) (*protos.Spectrum, error) {
	specType := protos.SpectrumType_SPECTRUM_UNKNOWN
	detectorId := ""
	meta := map[int32]*protos.ScanMetaDataItem{}

	for _, m := range detector.Meta {
		if m.LabelIdx >= int32(len(metaLabels)) {
			return nil, fmt.Errorf("LabelIdx %v out of range when reading meta", m.LabelIdx)
		}

		label := metaLabels[m.LabelIdx]
		if m.LabelIdx == int32(detectorIdIdx) {
			// Verify type
			if t := metaTypes[m.LabelIdx]; t == protos.Experiment_MT_STRING {
				detectorId = m.Svalue
			} else {
				return nil, fmt.Errorf("Unexpected %v when reading detector id", t)
			}
		} else if m.LabelIdx == int32(readtypeIdx) {
			// Verify type
			if t := metaTypes[m.LabelIdx]; t == protos.Experiment_MT_STRING {
				// These are hard-coded string values
				specType = utils.StringToSpectrumType(m.Svalue)
			} else {
				return nil, fmt.Errorf("Unexpected %v when reading spectrum type", t)
			}
			// It's just meta-data to save, however, we don't need to save PMC in here!
		} else if label != "PMC" {
			// Check that this slot isn't taken
			if _, ok := meta[m.LabelIdx]; ok {
				return nil, fmt.Errorf("Conflicting label index %v when reading spectrum meta", m.LabelIdx)
			}

			mSave := &protos.ScanMetaDataItem{}

			if t := metaTypes[m.LabelIdx]; t == protos.Experiment_MT_STRING {
				mSave.Value = &protos.ScanMetaDataItem_Svalue{Svalue: m.Svalue}
			} else if t == protos.Experiment_MT_INT {
				mSave.Value = &protos.ScanMetaDataItem_Ivalue{Ivalue: m.Ivalue}
			} else if t == protos.Experiment_MT_FLOAT {
				mSave.Value = &protos.ScanMetaDataItem_Fvalue{Fvalue: m.Fvalue}
			} else {
				return nil, fmt.Errorf("Unknown type %v for meta label: %v when reading spectrum type", t, label)
			}

			meta[m.LabelIdx] = mSave
		}
	}

	// If we didn't get anything, complain
	if len(detectorId) <= 0 {
		return nil, errors.New("Failed to read detector id")
	} else if specType == protos.SpectrumType_SPECTRUM_UNKNOWN {
		return nil, errors.New("Failed to read spectrum type")
	}

	spectrum := &protos.Spectrum{
		Detector: detectorId,
		Type:     specType,
		Meta:     meta,
		MaxCount: uint32(detector.SpectrumMax),
		Counts:   utils.ConvertIntSlice[uint32](detector.Spectrum),
	}

	return spectrum, nil
}

func HandleSpectrumUploadReq(req *protos.SpectrumUploadReq, hctx wsHelpers.HandlerContext) (*protos.SpectrumUploadResp, error) {
	exprPB, err := beginDatasetFileReq(req.ScanId, hctx)
	if err != nil {
		return nil, err
	}

	// scanItem, err := scan.ReadScanItem(req.ScanId, hctx.Svcs.MongoDB)
	// if err != nil {
	// 	return nil, err
	// }

	// Lets check that spectra uploaded are:
	// - The same size as existing
	// - Not named something weird/have names that are too long/clashing with spectrum expressions, eg bulk(A). So no
	//   funny character business - maybe just allow AlNum and '??
	// - For valid existing location indexes
	// - Not overwriting existing detector spectra. Eg if there's an "A" spectrum, new upload can't be "A", we append
	//   a suffix so save as "A'". We do allow overwriting a suffixed detectors spectrum though, so "A'" can be edited
	// We save each upload in a separate file in S3 where our scan is stored (in a separate sub-dir) until the last spectra
	// arrive, at which point we merge all the new spectra into the dataset.bin file.
	// Longer-term if we have huge data-sets this won't be a valid way to operate but for operating with PIXL data this
	// should suffice for now. Re-organising for longer-term storage will require other re-architecting anyway.

	// NOTE: more than 1 client uploading spectra to a scan (even if they're differently named) WILL FAIL!!!
	// TODO: Fix this - perhaps force requestor to include a unique ID for this upload job, including that in every
	//       message uploaded??

	// Reject badly named spectra straight up
	err = wsHelpers.CheckValidDetectorNames(req.SpectraPerLocation)
	if err != nil {
		return nil, err
	}

	// If it's not the last, we just save
	spectraUploadSubdir := "spectra-upload"

	lastLocUploaded := int(req.FirstLocationIndex) + len(req.SpectraPerLocation)
	if lastLocUploaded < len(exprPB.Locations) {
		// If we're the first upload, clear them!
		if req.FirstLocationIndex == 0 {
			spectraUploadPath := filepaths.GetScanFilePath(req.ScanId, spectraUploadSubdir)
			hctx.Svcs.Log.Infof("Emptying temp spectra upload directory s3://%v/%v for %v", hctx.Svcs.Config.DatasetsBucket, spectraUploadPath, req.ScanId)

			err = hctx.Svcs.FS.EmptyObjects(hctx.Svcs.Config.DatasetsBucket, spectraUploadPath)
			if err != nil {
				hctx.Svcs.Log.Errorf("Failed to EmptyObjects for s3://%v/%v. Error: %v", hctx.Svcs.Config.DatasetsBucket, spectraUploadPath, err)
			}
		}

		// Just save the file
		fileName := fmt.Sprintf("%v/%06d.bin", spectraUploadSubdir, req.FirstLocationIndex)
		s3Path := filepaths.GetScanFilePath(req.ScanId, fileName)

		reqBytes, err := proto.Marshal(req)
		if err != nil {
			return nil, fmt.Errorf("Failed to serialise spectrum upload file %v. Error: %v", s3Path, err)
		}

		hctx.Svcs.Log.Infof("Writing temp spectra upload file: s3://%v/%v", hctx.Svcs.Config.DatasetsBucket, s3Path)
		err = hctx.Svcs.FS.WriteObject(hctx.Svcs.Config.DatasetsBucket, s3Path, reqBytes)
		if err != nil {
			return nil, fmt.Errorf("Failed to write spectrum upload file %v. Error: %v", s3Path, err)
		}

		// Otherwise we've written it, yay!
	} else {
		// ELSE: It looks like this was the last upload, so process it all and merge with existing spectra in the file
		s3Path := filepaths.GetScanFilePath(req.ScanId, spectraUploadSubdir)

		hctx.Svcs.Log.Infof("Last spectra upload received for %v. Reading all upload chunks from %v ...", req.ScanId, s3Path)
		allSpectra, err := wsHelpers.ReadSpectraUploads(s3Path, hctx.Svcs)
		if err != nil {
			return nil, fmt.Errorf("Failed to read uploaded spectra: %v", err)
		}

		// Finish off with the batch
		if req.FirstLocationIndex != uint32(len(allSpectra)) {
			return nil, fmt.Errorf("Last spectrum list start index expected to be %v, got %v", len(allSpectra), req.FirstLocationIndex)
		}

		allSpectra = append(allSpectra, req.SpectraPerLocation...)

		hctx.Svcs.Log.Infof("Merging upload and existing spectra for scan %v...", req.ScanId)

		if err = wsHelpers.MergeSpectra(exprPB, allSpectra, true); err != nil {
			return nil, fmt.Errorf("Failed merge uploaded spectra with existing scan data: %v", err)
		}

		// Back up original scan file if its not already
		s3Path = filepaths.GetScanFilePath(req.ScanId, "orig_"+filepaths.DatasetFileName)
		doBackup := false
		if exists, _, err := hctx.Svcs.FS.ObjectExists(hctx.Svcs.Config.DatasetsBucket, s3Path); err != nil {
			// Can't determine if backup file exists, try backup anyway
			hctx.Svcs.Log.Errorf("Failed to determine if scan file backup exists: %v. Will attempt backup anyway...", err)
			doBackup = true
		} else if !exists {
			// Doesn't exist, do it for sure
			doBackup = true
		}

		if doBackup {
			s3PathOrig := filepaths.GetScanFilePath(req.ScanId, filepaths.DatasetFileName)
			hctx.Svcs.Log.Infof("Backing up original scan file s3://%v/%v to s3://%v/%v...", hctx.Svcs.Config.DatasetsBucket, s3PathOrig, hctx.Svcs.Config.DatasetsBucket, s3Path)

			err = hctx.Svcs.FS.CopyObject(hctx.Svcs.Config.DatasetsBucket, s3PathOrig, hctx.Svcs.Config.DatasetsBucket, s3Path)
			if err != nil {
				hctx.Svcs.Log.Errorf("Failed to back up original scan file: %v", err)
			}
		}

		// Overwrite the original scan data file
		hctx.Svcs.Log.Infof("Writing new scan file for %v...", req.ScanId)
		if exprData, err := proto.Marshal(exprPB); err != nil {
			return nil, fmt.Errorf("Failed to serialise scan data: %v", err)
		} else {
			s3Path = filepaths.GetScanFilePath(req.ScanId, filepaths.DatasetFileName)
			err = hctx.Svcs.FS.WriteObject(hctx.Svcs.Config.DatasetsBucket, s3Path, exprData)

			if err != nil {
				return nil, fmt.Errorf("Failed to write modified scan file: %v", err)
			}

			// NOTE: At this point we DON'T need to re-run the diffraction detector - it was all about A & B, but we now
			//       have some undefined user-edited set of spectra with A & B unchanged. Diffraction DB is still valid!
			// TODO: At this point we could delete the uploaded spectra dir - only keeping it around for now for debugging purposes!

			hctx.Svcs.Log.Infof("Notifying clients of scan spectra change for %v", req.ScanId)

			// Also, if we have it locally cached, clear it
			wsHelpers.ClearCacheForScanId(req.ScanId, hctx.Svcs.TimeStamper, hctx.Svcs.Log)

			// Notify out that a scan changed
			hctx.Svcs.Notifier.SysNotifyScanChanged(req.ScanId)
			//hctx.Svcs.Notifier.NotifyUpdatedScan(scanItem.Title, req.ScanId)
		}
	}

	// Success!
	return &protos.SpectrumUploadResp{}, nil
}

// Quick message to query the list of detectors we have spectra for
func HandleSpectrumDetectorsReq(req *protos.SpectrumDetectorsReq, hctx wsHelpers.HandlerContext) (*protos.SpectrumDetectorsResp, error) {
	exprPB, err := beginDatasetFileReq(req.ScanId, hctx)
	if err != nil {
		return nil, err
	}

	detectorIdIdx, readtypeIdx := wsHelpers.GetScanMetaIndexes(exprPB)
	detectors := map[string]bool{}

	// Run through all locations
	for _, loc := range exprPB.Locations {
		// And all detectors
		for _, det := range loc.Detectors {
			// If we find the detector ID, add it to our list
			detector := ""
			readType := 0

			for _, m := range det.Meta {
				if m.LabelIdx == int32(detectorIdIdx) {
					//detectors[m.Svalue] = true
					detector = m.Svalue
				}
				if m.LabelIdx == int32(readtypeIdx) {
					if len(m.Svalue) > 0 {
						readType = int(utils.StringToSpectrumType(m.Svalue))
					} else {
						readType = int(m.Ivalue)
					}
				}
			}

			if len(detector) > 0 &&
				(readType == int(protos.SpectrumType_SPECTRUM_NORMAL) || readType == int(protos.SpectrumType_SPECTRUM_BULK)) {
				// Only mark it if we have a normal (or bulk, for case of not-yet-downlinked normal spectra) spectrum for this detector
				detectors[detector] = true
			}
		}

		// Assume we have the same detectors defined at each location...
		if len(detectors) > 0 {
			break
		}
	}

	detectorList := utils.GetMapKeys(detectors)
	sort.Strings(detectorList)

	return &protos.SpectrumDetectorsResp{DetectorId: detectorList}, nil
}

func HandleSpectrumRangeCalcReq(req *protos.SpectrumRangeCalcReq, hctx wsHelpers.HandlerContext) (*protos.SpectrumRangeCalcResp, error) {
	// if err := wsHelpers.CheckStringField(&req.ScanId, "ScanId", 1, wsHelpers.IdFieldMaxLength*2); err != nil {
	// 	return nil, err
	// }

	// Get scan file
	exprPB, err := beginDatasetFileReq(req.ScanId, hctx)
	if err != nil {
		return nil, err
	}

	result, err := wsHelpers.GenerateSpectrumRangeWithOp(req.Op, req.Detectors, req.ReadType, req.ChannelStart, req.ChannelEnd, exprPB)
	if err != nil {
		return nil, err
	}

	values := make([]*protos.MemPMCDataValue, len(result.Values))
	for c, v := range result.Values {
		values[c] = &protos.MemPMCDataValue{
			Pmc:         uint32(v.PMC),
			Value:       float32(v.Value),
			IsUndefined: v.IsUndefined,
			Label:       v.Label,
		}
	}

	// TODO: Maybe remove this/make it all dependent on the same structures/code instead of copying stuff here...
	result2 := &protos.MemPMCDataValues{
		MinValue: float32(*result.ValueRange.Min),
		MaxValue: float32(*result.ValueRange.Max),
		IsBinary: result.IsBinary,
		Warning:  result.Warning,
		Values:   values,
	}

	return &protos.SpectrumRangeCalcResp{Result: result2}, nil
}
