package main

import (
	"flag"
	"fmt"
	"log"
	"path"
	"slices"
	"strings"
	"time"

	"github.com/pixlise/core/v4/core/awsutil"
	"github.com/pixlise/core/v4/core/fileaccess"
	"github.com/pixlise/core/v4/core/utils"
)

func main() {
	var fsSrc fileaccess.FileAccess
	var fsDest fileaccess.FileAccess

	var srcBucket, destBucket,
		srcPath, destPath,
		startDate, endDate string

	flag.StringVar(&srcBucket, "srcBucket", "", "Source bucket - blank if using local disk")
	flag.StringVar(&destBucket, "destBucket", "", "Source bucket - blank if using local disk")

	flag.StringVar(&srcPath, "srcPath", "", "Source path, generally in S3 it'll be /Activity")
	flag.StringVar(&destPath, "destPath", "", "Dest path")

	flag.StringVar(&startDate, "startDate", "", "Start date")
	flag.StringVar(&endDate, "endDate", "", "End date")

	flag.Parse()

	if len(srcBucket) > 0 || len(destBucket) > 0 {
		// Get a session for the bucket region
		sess, err := awsutil.GetSession()
		if err != nil {
			log.Fatalf("Failed to create AWS session. Error: %v", err)
		}

		s3svc, err := awsutil.GetS3(sess)
		if err != nil {
			log.Fatalf("Failed to create AWS S3 service. Error: %v", err)
		}

		if len(srcBucket) > 0 {
			fsSrc = fileaccess.MakeS3Access(s3svc)
		}
		if len(destBucket) > 0 {
			fsDest = fileaccess.MakeS3Access(s3svc)
		}
	}
	if len(srcBucket) <= 0 {
		fsSrc = &fileaccess.FSAccess{}
	}

	if len(destBucket) <= 0 {
		fsDest = &fileaccess.FSAccess{}
	}

	// Intead of listing files, because we'd have bazillions, just start from the first date and loop
	// to the end date. If we find any files by listing using the date as a prefix, we won't have so much
	// in the listing
	dates := []string{startDate}
	tStart, err := time.Parse("2006-01-02", startDate)
	if err != nil {
		log.Fatal(err)
	}

	tEnd, err := time.Parse("2006-01-02", endDate)
	if err != nil {
		log.Fatal(err)
	}

	for t := tStart.Add(time.Duration(24) * time.Hour); t.UnixMilli() <= tEnd.UnixMilli(); t = t.Add(time.Duration(24) * time.Hour) {
		dates = append(dates, t.Format("2006-01-02"))
	}

	for _, theDate := range dates {
		fmt.Printf("Processing: %v\n", theDate)

		destP := path.Join(destPath, theDate+".json")
		exists, _, err := fsDest.ObjectExists(destBucket, destP)
		if err != nil {
			log.Fatalf("Failed to check if dst %v exists: %v", theDate, err)
		}
		if exists {
			fmt.Printf("  Skipping (already exists)...\n")
			continue
		}

		srcP := path.Join(srcPath, theDate)
		if len(srcBucket) <= 0 {
			// If we use ListObjects locally it goes a bit silly because it cd .. and does a listing
			// that way for some kind of S3 compatibility situation so it's easier to just check it here
			exists, _, err = fsSrc.ObjectExists(srcBucket, srcP)
			if err != nil {
				log.Fatalf("Failed to check if src %v exists: %v", theDate, err)
			}
			if !exists {
				fmt.Printf("  Skipping (no such date in src)...\n")
				continue
			}
		}

		files, err := fsSrc.ListObjects(srcBucket, srcP)
		if err != nil {
			fmt.Printf("No activity found for %v\n", theDate)
		} else {
			entries := map[int64][][]byte{}
			for _, f := range files {
				p := f
				data, err := fsSrc.ReadObject(srcBucket, p)
				if err != nil {
					log.Fatalf("Failed to read: bucket=%v, path=%v. Error: %v", srcBucket, p, err)
				}

				if len(data) <= 0 {
					fmt.Printf("  Skipping empty file bucket=%v, path=%v\n", srcBucket, p)
					continue
				}

				// Tease out the time stamp so we can sort it
				header := string(data)[0:70]
				token := `"Time": "`
				pos := strings.Index(header, token)
				if pos < 0 {
					log.Fatalf("Failed to read time stamp from: bucket=%v, path=%v", srcBucket, p)
				}
				header = header[pos+len(token):]
				pos = strings.Index(header, "\"")
				if pos < 0 {
					log.Fatalf("Failed to read end of time stamp from: bucket=%v, path=%v", srcBucket, p)
				}
				header = header[0:pos]

				t, err := time.Parse(time.RFC3339Nano, header)
				if err != nil {
					log.Fatalf("Failed to parse time stamp from: bucket=%v, path=%v. Error: %v", srcBucket, p, err)
				}

				if _, ok := entries[t.UnixMilli()]; !ok {
					entries[t.UnixMilli()] = [][]byte{}
				}
				entries[t.UnixMilli()] = append(entries[t.UnixMilli()], data)
			}

			keys := utils.GetMapKeys(entries)
			if len(keys) > 0 {
				slices.Sort(keys)

				out := []byte{'{'}
				for c, k := range keys {
					msgs, ok := entries[k]
					if !ok {
						log.Fatalf("Entry %v not found when writing output", k)
					}
					// Append it
					if c > 0 {
						out = append(out, ',', '\n')
					}
					out = fmt.Appendf(out, "\"%v\": [", k)
					for c2, msg := range msgs {
						if c2 > 0 {
							out = append(out, ',', '\n')
						}
						out = append(out, msg...)
					}
					out = append(out, ']')
				}

				err = fsDest.WriteObject(destBucket, destP, out)
				if err != nil {
					log.Fatalf("Failed to write %v bytes to: bucket=%v, path=%v", len(out), destBucket, destP)
				}
			} else {
				fmt.Printf("  Skipping (no files found for date in src)...\n")
			}
		}
	}
}
