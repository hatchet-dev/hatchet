import type { ChartConfig } from '@/components/v1/ui/chart';
import {
  ChartContainer,
  ChartTooltip,
  ChartTooltipContent,
} from '@/components/v1/ui/chart';
import { capitalize, cn } from '@/lib/utils';
import { useState, useMemo, useRef } from 'react';
import {
  CartesianGrid,
  XAxis,
  YAxis,
  ReferenceArea,
  ResponsiveContainer,
  Bar,
  BarChart,
  LineChart,
  Line,
  Area,
  AreaChart,
} from 'recharts';

export type DataPoint<T extends string> = Record<T, number> & {
  date: string;
};

const getNextActiveLabel = (activeLabel: string, data: DataPoint<string>[]) => {
  const currentIndex = data.findIndex((d) => d.date === activeLabel);
  if (currentIndex === -1) {
    return null;
  }

  // if we're at the end of the data, determine the time between the last two data points and add that to the last date
  if (currentIndex === data.length - 1) {
    const lastDate = new Date(data[currentIndex].date);
    const secondLastDate = new Date(data[currentIndex - 1].date);
    const diff = lastDate.getTime() - secondLastDate.getTime();
    return new Date(lastDate.getTime() + diff).toISOString();
  }

  return data[currentIndex + 1]?.date || activeLabel;
};

const getPrevActiveLabel = (activeLabel: string, data: DataPoint<string>[]) => {
  const currentIndex = data.findIndex((d) => d.date === activeLabel);
  if (currentIndex === -1) {
    return activeLabel;
  }

  // if we're at the start of the data, determine the time between the first two data points and subtract that from the first date
  if (currentIndex === 0) {
    const firstDate = new Date(data[currentIndex].date);
    const secondDate = new Date(data[currentIndex + 1].date);
    const diff = secondDate.getTime() - firstDate.getTime();
    return new Date(firstDate.getTime() - diff).toISOString();
  }

  return data[currentIndex - 1]?.date || activeLabel;
};

type ZoomableChartProps<T extends string> = {
  data: DataPoint<T>[];
  colors?: Record<string, string>;
  zoom?: (startTime: string, endTime: string) => void;
  showYAxis?: boolean;
  kind: 'bar' | 'line' | 'area';
  className?: string;
  stacked?: boolean;
  yScale?: 'linear' | 'sqrt';
};

export function ZoomableChart<T extends string>({
  data,
  colors,
  zoom,
  showYAxis = true,
  kind = 'bar',
  className,
  stacked = false,
  yScale = 'linear',
}: ZoomableChartProps<T>) {
  const [refAreaLeft, setRefAreaLeft] = useState<string | null>(null);
  const [refAreaRight, setRefAreaRight] = useState<string | null>(null);
  const [actualRefAreaLeft, setActualRefAreaLeft] = useState<string | null>(
    null,
  );
  const [actualRefAreaRight, setActualRefAreaRight] = useState<string | null>(
    null,
  );
  const [isSelecting, setIsSelecting] = useState(false);
  const chartRef = useRef<HTMLDivElement>(null);

  const chartConfig = useMemo<ChartConfig>(() => {
    const keys = Object.keys(data[0] || {}).filter((key) => key !== 'date');
    return keys.reduce<ChartConfig>((acc, key, index) => {
      let color = `hsl(${(index * 360) / keys.length}, 70%, 50%)`;

      if (colors && colors[key]) {
        color = colors[key];
      }

      if (index < 5) {
        color = `hsl(var(--chart-${index + 1}))`;
      }

      acc[key] = {
        label: capitalize(key),
        color: colors?.[key] || color,
      };
      return acc;
    }, {});
  }, [data, colors]);

  const handleMouseDown = (e: { activeLabel?: string }) => {
    if (e.activeLabel) {
      setRefAreaLeft(e.activeLabel);
      setActualRefAreaLeft(getPrevActiveLabel(e.activeLabel, data));
      setIsSelecting(true);
    }
  };

  const handleMouseMove = (e: { activeLabel?: string }) => {
    if (isSelecting && e.activeLabel) {
      setRefAreaRight(e.activeLabel);
      setActualRefAreaRight(getNextActiveLabel(e.activeLabel, data));
    }
  };

  const handleMouseUp = () => {
    if (actualRefAreaLeft && actualRefAreaRight) {
      const [left, right] = [actualRefAreaLeft, actualRefAreaRight].sort();
      zoom?.(left, right);
    }
    setRefAreaLeft(null);
    setActualRefAreaLeft(null);
    setRefAreaRight(null);
    setActualRefAreaRight(null);
    setIsSelecting(false);
  };

  const minDate = new Date(
    Math.min(...data.map((d) => new Date(d.date).getTime())),
  );
  const maxDate = new Date(
    Math.max(...data.map((d) => new Date(d.date).getTime())),
  );

  const formatXAxis = (tickItem: string) => {
    const date = new Date(tickItem);
    const timeDiff = maxDate.getTime() - minDate.getTime();
    const oneDay = 24 * 60 * 60 * 1000;
    const sevenDays = 7 * oneDay;

    if (timeDiff > sevenDays) {
      return date.toLocaleDateString([], { month: 'short', day: 'numeric' });
    } else if (timeDiff > oneDay) {
      return `${date.toLocaleDateString([], { month: 'short', day: 'numeric' })} ${date.toLocaleTimeString([], { hour: '2-digit', minute: '2-digit' })}`;
    } else {
      return date.toLocaleTimeString([], {
        hour: '2-digit',
        minute: '2-digit',
      });
    }
  };

  const dataKeys = Object.keys(data[0] || {}).filter(
    (key): key is T => key !== 'date',
  );

  return (
    <ChartContainer
      config={chartConfig}
      className={cn('h-[200px] min-h-[200px] w-full', className)}
    >
      <div className="h-full" ref={chartRef} style={{ touchAction: 'none' }}>
        {getChildChart(kind, {
          data,
          showYAxis,
          formatXAxis,
          handleMouseDown,
          handleMouseMove,
          handleMouseUp,
          refAreaLeft,
          refAreaRight,
          chartConfig,
          dataKeys,
          stacked,
          yScale,
        })}
      </div>
    </ChartContainer>
  );
}

function getChildChart<T extends string>(
  kind: 'bar' | 'line' | 'area',
  props: ChildChartProps<T>,
) {
  switch (kind) {
    case 'bar':
      return <ChildBarChart {...props} />;
    case 'line':
      return <ChildLineChart {...props} />;
    case 'area':
      return <ChildAreaChart {...props} />;
  }
}

type ChildChartProps<T extends string> = {
  data: DataPoint<T>[];
  showYAxis?: boolean;
  formatXAxis: (tickItem: string) => string;
  handleMouseDown: (e: { activeLabel?: string }) => void;
  handleMouseMove: (e: { activeLabel?: string }) => void;
  handleMouseUp: () => void;
  refAreaLeft: string | null;
  refAreaRight: string | null;
  chartConfig: ChartConfig;
  dataKeys: T[];
  stacked?: boolean;
  yScale?: 'linear' | 'sqrt';
};

function ChildBarChart<T extends string>({
  data,
  showYAxis = true,
  formatXAxis,
  handleMouseDown,
  handleMouseMove,
  handleMouseUp,
  refAreaLeft,
  refAreaRight,
  chartConfig,
  dataKeys,
  stacked = false,
  yScale = 'linear',
}: ChildChartProps<T>) {
  return (
    <ResponsiveContainer width="100%" height="100%">
      <BarChart
        data={data}
        margin={{
          left: 0,
          right: 0,
          // minPointSize can push the top segment of the tallest bar 1px past
          // the domain max; reserve it in pixels since a domain multiplier
          // gives too little room once the scale is sqrt.
          top: 1,
          bottom: 0,
        }}
        onMouseDown={handleMouseDown}
        onMouseMove={handleMouseMove}
        onMouseUp={handleMouseUp}
      >
        <CartesianGrid vertical={false} />
        <XAxis
          dataKey="date"
          tickFormatter={formatXAxis}
          tickLine={false}
          axisLine={false}
          tickMargin={4}
          minTickGap={16}
          style={{ fontSize: '10px', userSelect: 'none' }}
        />
        {/* Rendered even when hidden so the scale applies without visible ticks.
            sqrt keeps ordinary buckets readable when one bucket is orders of
            magnitude larger, at the cost of heights no longer being linear. */}
        <YAxis
          hide={!showYAxis}
          scale={yScale}
          domain={[0, 'auto']}
          tickLine={false}
          axisLine={false}
          tickMargin={4}
          style={{ fontSize: '10px', userSelect: 'none' }}
        />
        <ChartTooltip
          content={
            <ChartTooltipContent
              className="w-[150px] font-mono text-xs sm:w-[200px] sm:text-xs"
              labelFormatter={(value: string) =>
                new Date(value).toLocaleString()
              }
            />
          }
        />
        {dataKeys.map((key) => (
          <Bar
            key={key}
            type="monotone"
            dataKey={key}
            fillOpacity={1}
            fill={chartConfig[key].color}
            isAnimationActive={false}
            stackId={stacked ? 'stack' : undefined}
            // A small count next to a large one (e.g. a few failures among
            // thousands of successes) scales to a fraction of a pixel; keep
            // any non-zero segment at least 1px so it stays visible. The value
            // recharts passes is the stack's running total, not this segment's
            // count, so look the segment up by index.
            minPointSize={(_, index) => (data[index][key] > 0 ? 1 : 0)}
          />
        ))}

        {refAreaLeft && refAreaRight && (
          <ReferenceArea
            x1={refAreaLeft}
            x2={refAreaRight}
            strokeOpacity={0.3}
            fill="hsl(var(--foreground))"
            fillOpacity={0.1}
          />
        )}
      </BarChart>
    </ResponsiveContainer>
  );
}

function ChildLineChart<T extends string>({
  data,
  showYAxis = true,
  formatXAxis,
  handleMouseDown,
  handleMouseMove,
  handleMouseUp,
  refAreaLeft,
  refAreaRight,
  chartConfig,
  dataKeys,
  yScale = 'linear',
}: ChildChartProps<T>) {
  return (
    <ResponsiveContainer width="100%" height="100%">
      <LineChart
        data={data}
        margin={{
          left: 0,
          right: 0,
          top: 0,
          bottom: 0,
        }}
        onMouseDown={handleMouseDown}
        onMouseMove={handleMouseMove}
        onMouseUp={handleMouseUp}
      >
        <CartesianGrid vertical={false} />
        <XAxis
          dataKey="date"
          tickFormatter={formatXAxis}
          tickLine={false}
          axisLine={false}
          tickMargin={4}
          minTickGap={16}
          style={{ fontSize: '10px', userSelect: 'none' }}
        />
        <YAxis
          hide={!showYAxis}
          scale={yScale}
          domain={[0, 'auto']}
          tickLine={false}
          axisLine={false}
          tickMargin={4}
          style={{ fontSize: '10px', userSelect: 'none' }}
        />
        <ChartTooltip
          content={
            <ChartTooltipContent
              className="w-[150px] font-mono text-xs sm:w-[200px] sm:text-xs"
              labelFormatter={(value: string) =>
                new Date(value).toLocaleString()
              }
            />
          }
        />
        {dataKeys.map((key) => {
          return (
            <Line
              key={key}
              type="monotone"
              dot={false}
              dataKey={key}
              stroke={chartConfig[key].color}
              fillOpacity={1}
              fill={chartConfig[key].color}
              isAnimationActive={false}
            />
          );
        })}

        {refAreaLeft && refAreaRight && (
          <ReferenceArea
            x1={refAreaLeft}
            x2={refAreaRight}
            strokeOpacity={0.3}
            fill="hsl(var(--foreground))"
            fillOpacity={0.1}
          />
        )}
      </LineChart>
    </ResponsiveContainer>
  );
}

function ChildAreaChart<T extends string>({
  data,
  showYAxis = true,
  formatXAxis,
  handleMouseDown,
  handleMouseMove,
  handleMouseUp,
  refAreaLeft,
  refAreaRight,
  chartConfig,
  dataKeys,
  yScale = 'linear',
}: ChildChartProps<T>) {
  return (
    <ResponsiveContainer width="100%" height="100%">
      <AreaChart
        data={data}
        margin={{
          left: 0,
          right: 0,
          top: 0,
          bottom: 0,
        }}
        onMouseDown={handleMouseDown}
        onMouseMove={handleMouseMove}
        onMouseUp={handleMouseUp}
      >
        <XAxis
          dataKey="date"
          tickFormatter={formatXAxis}
          tickLine={false}
          axisLine={false}
          tickMargin={4}
          minTickGap={48}
          style={{ fontSize: '10px', userSelect: 'none' }}
        />
        <YAxis
          hide={!showYAxis}
          scale={yScale}
          domain={[0, 'auto']}
          tickLine={false}
          axisLine={false}
          tickMargin={4}
          style={{ fontSize: '10px', userSelect: 'none' }}
        />
        <ChartTooltip
          content={
            <ChartTooltipContent
              className="w-[150px] font-mono text-xs sm:w-[200px] sm:text-xs"
              labelFormatter={(value: string) =>
                new Date(value).toLocaleString()
              }
            />
          }
        />
        {dataKeys.map((key) => {
          return (
            <Area
              key={key}
              type="monotone"
              dot={false}
              dataKey={key}
              stroke={chartConfig[key].color}
              fillOpacity={0.6}
              fill={chartConfig[key].color}
              isAnimationActive={false}
              stackId="a"
            />
          );
        })}

        {refAreaLeft && refAreaRight && (
          <ReferenceArea
            x1={refAreaLeft}
            x2={refAreaRight}
            strokeOpacity={0.3}
            fill="hsl(var(--foreground))"
            fillOpacity={0.1}
          />
        )}
      </AreaChart>
    </ResponsiveContainer>
  );
}
