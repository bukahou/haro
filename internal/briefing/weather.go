package briefing

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/bukahou/haro/internal/weather"
)

// 天气只在值得改主意的时候说：要带伞，或者比前一天明显冷、热。三个门槛都是定值，按常识定的，没有别的出处：
const (
	// umbrellaChance：降水概率到这么多就说要带伞。一半以上才说：再低的，多数日子其实不下，天天提醒带伞等于没提醒
	umbrellaChance = 50
	// umbrellaMillimeters：来源没给概率、只给了雨量时，一天到这么多算会下。1 毫米大约是地面全湿、走一会儿衣服会湿
	umbrellaMillimeters = 1.0
	// noticeableDegrees：最高温（没有就看最低温）差这么多算明显冷、热。5 度大约要加、减一件衣服，天天都有的两三度不说
	noticeableDegrees = 5.0
)

const (
	// weatherDays 是一次查几天：今天、明天，多一天是给家在别的时区的（那边的「今天」可能差一天）
	weatherDays = 3
	// weatherFresh：查到的多久以内能拿来说、App 里打开简报时不用再查。出简报的那一刻总是现查。定值
	weatherFresh = 6 * time.Hour
	// 查一次最多等多久：出简报时、App 里打开时（人在等）。定值
	producingWait = 30 * time.Second
	openingWait   = 6 * time.Second
	// failedPause：刚没查到，这么久以内打开简报时不再去查。定值
	failedPause = 2 * time.Minute
)

// weatherFacts 是要说的天气；零值 = 没有要说的。
type weatherFacts struct {
	unknown   bool     // 这会儿没查到
	umbrella  bool     // 要带伞
	chance    *float64 // 降水概率；nil = 来源只给了雨量
	amount    *float64
	change    float64 // 比前一天高几度（负的 = 冷了）；不到 noticeableDegrees 的写 0
	high, low *float64
}

// placeKey 是粗略的坐标（约 10 公里）：按网络位置推定的家每次差一点，不当成搬了家。
func placeKey(place weather.Place) string {
	return fmt.Sprintf("%.1f,%.1f", place.Latitude, place.Longitude)
}

// judge 从两天的天气判断要说什么；before 是前一天的，没有时 hasBefore 为 false（只看要不要带伞）。
func judge(on, before dayWeather, hasBefore bool) weatherFacts {
	facts := weatherFacts{chance: on.rainChance, amount: on.rainMM, high: on.high, low: on.low}
	if on.rainChance != nil {
		facts.umbrella = *on.rainChance >= umbrellaChance
	} else {
		facts.umbrella = on.rainMM != nil && *on.rainMM >= umbrellaMillimeters
	}
	if hasBefore && before.place == on.place {
		for _, pair := range [][2]*float64{{on.high, before.high}, {on.low, before.low}} {
			if pair[0] == nil || pair[1] == nil {
				continue
			}
			if change := math.Round(*pair[0] - *pair[1]); math.Abs(change) >= noticeableDegrees {
				facts.change = change
			}
			break // 最高温两天都有就只看它：一天里人多半在白天出门
		}
	}
	return facts
}

// weatherOf 是 day 那天的天气有什么要说的：和它前一天比。lookUp 是要不要去查（wait 是最多等多久）；没设家、没开天气的没有要说的。
func (s *Service) weatherOf(ctx context.Context, person string, day time.Time, lookUp lookup) (weatherFacts, error) {
	if s.opts.Forecaster == nil || s.opts.Home == nil {
		return weatherFacts{}, nil
	}
	stored := func() (on dayWeather, age time.Duration, err error) {
		on, ok, err := s.opts.Store.weatherOn(ctx, person, day)
		if !ok {
			return on, neverLookedUp, err
		}
		return on, s.opts.Now().Sub(on.fetchedAt), err
	}
	on, age, err := stored()
	if err != nil {
		return weatherFacts{}, err
	}
	if lookUp.wait > 0 && age > lookUp.fresh && !s.weatherJustFailed(person, lookUp) {
		switch err := s.refreshWeather(ctx, person, lookUp.wait); {
		case errors.Is(err, weather.ErrHomeNotSet):
			return weatherFacts{}, nil
		case err != nil:
			s.logger.Warn("简报：天气没查到", "person", person, "err", err)
		}
		if on, age, err = stored(); err != nil {
			return weatherFacts{}, err
		}
	}
	if age > weatherFresh { // 太旧的（多半是昨晚查的）不拿来说
		return weatherFacts{unknown: lookUp.wait > 0}, nil
	}
	before, hasBefore, err := s.opts.Store.weatherOn(ctx, person, day.AddDate(0, 0, -1))
	if err != nil {
		return weatherFacts{}, err
	}
	return judge(on, before, hasBefore), nil
}

// neverLookedUp 比哪个「多久以内」都久。
const neverLookedUp = time.Duration(math.MaxInt64)

// lookup 是这一次查不查天气：手上的多旧以内不用查、最多等多久（0 = 不查，只看存着的）。
type lookup struct {
	fresh, wait time.Duration
}

var (
	lookupProducing = lookup{fresh: 0, wait: producingWait}
	lookupOpening   = lookup{fresh: weatherFresh, wait: openingWait}
	lookupNever     = lookup{}
)

func (s *Service) weatherJustFailed(person string, lookUp lookup) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	failed, ok := s.weatherFailed[person]
	return lookUp == lookupOpening && ok && s.opts.Now().Sub(failed) < failedPause
}

// refreshWeather 查一次家里的天气，存下来。
func (s *Service) refreshWeather(ctx context.Context, person string, wait time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	place, err := s.opts.Home.Home(ctx, person)
	if err != nil {
		if !errors.Is(err, weather.ErrHomeNotSet) {
			s.noteWeather(person, false)
		}
		return err
	}
	forecast, err := s.opts.Forecaster.ForecastFor(ctx, place, weatherDays)
	s.noteWeather(person, err == nil)
	if err != nil {
		return err
	}
	return s.opts.Store.keepWeather(ctx, person, placeKey(place), forecast.Days, s.opts.Now())
}

func (s *Service) noteWeather(person string, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ok {
		delete(s.weatherFailed, person)
	} else {
		s.weatherFailed[person] = s.opts.Now()
	}
}
